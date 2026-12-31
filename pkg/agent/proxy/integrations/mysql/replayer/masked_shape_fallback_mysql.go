package replayer

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type mysqlMaskedClearIDSlot struct{}

// maxMySQLMaskedClearIDEntries bounds the per-store clear-ID hash set
// (~4 MiB of 16-byte hashes). Exceeding the cap fails closed so masked
// fallback never serves another customer's recorded clear-text ID.
const maxMySQLMaskedClearIDEntries = 262144

// mysqlMaskedClearIDState caches [16]byte hashes of (shapeKey, field, val)
// across the entire recorded set (including all tests and off-heap giant
// cohorts) keyed on mysqlKnownSetKey and invalidated on restage. It retains
// zero *models.Mock pointers and deduplicates concurrent cold builds via
// singleflight.
type mysqlMaskedClearIDState struct {
	mu        sync.Mutex
	armed     bool
	built     bool
	builtKey  uint64
	failedKey uint64
	building  chan struct{}
	hashes    map[[16]byte]struct{}
}

func (s *mysqlMaskedClearIDState) armWhenRestaged(mockDb integrations.MockMemDb) {
	s.mu.Lock()
	if s.armed {
		s.mu.Unlock()
		return
	}
	s.armed = true
	s.mu.Unlock()
	integrations.WhenRestaged(mockDb, mysqlMaskedClearIDSlot{}, func() {
		s.mu.Lock()
		s.armed = false
		s.built = false
		s.builtKey = 0
		s.failedKey = 0
		s.hashes = nil
		s.mu.Unlock()
	})
}

func mysqlMaskedClearIDHash(shapeKey, field, val string) [16]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(field))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(val))
	var full [32]byte
	h.Sum(full[:0])
	var out [16]byte
	copy(out[:], full[:16])
	return out
}

func addMySQLMockClearIDHashes(m *models.Mock, hashes map[[16]byte]struct{}, capLimit int) bool {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return true
	}
	req := &m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return true
	}
	switch req.Header.Type {
	case comStmtExecute:
		q := req.StoredQuery()
		if q == "" {
			return true
		}
		stmtID := sqlStatementIdentity(q)
		stmtFold := foldKey(stmtID)
		if stmtFold == "" {
			return true
		}
		paramCount := countSQLPlaceholders(stmtID)
		if paramCount <= 0 {
			paramCount = -1
		}
		shapeKey := "exec:" + stmtFold
		for _, e := range extractMySQLExecClearEntriesFromMock(m, paramCount) {
			if e.Field == "" || e.Value == "" {
				continue
			}
			k := mysqlMaskedClearIDHash(shapeKey, e.Field, e.Value)
			if _, exists := hashes[k]; exists {
				continue
			}
			if len(hashes) >= capLimit {
				return false
			}
			hashes[k] = struct{}{}
		}
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || strings.TrimSpace(qp.Query) == "" {
			return true
		}
		stmtID := sqlStatementIdentity(qp.Query)
		nullMask := maskSQLLiteralsIgnoringNull(stmtID)
		if nullMask == "" {
			return true
		}
		shapeKey := "query:" + nullMask
		for _, e := range extractMySQLQueryClearEntries(stmtID) {
			if e.Field == "" || e.Value == "" {
				continue
			}
			k := mysqlMaskedClearIDHash(shapeKey, e.Field, e.Value)
			if _, exists := hashes[k]; exists {
				continue
			}
			if len(hashes) >= capLimit {
				return false
			}
			hashes[k] = struct{}{}
		}
	}
	return true
}

func buildMySQLMaskedClearIDHashes(ctx context.Context, mockDb integrations.MockMemDb, capLimit int) (map[[16]byte]struct{}, bool) {
	if root := unwrapMySQLRootMockDb(mockDb); root != nil {
		mockDb = root
	}
	hashes := make(map[[16]byte]struct{}, 128)
	cleanBuild := true
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			cleanBuild = false
			return false
		}
		m, err := load()
		if err != nil {
			cleanBuild = false
			return false
		}
		if !addMySQLMockClearIDHashes(m, hashes, capLimit) {
			cleanBuild = false
			return false
		}
		return true
	}

	whole, err := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
	if err != nil {
		cleanBuild = false
	} else if !whole {
		w2, err2 := integrations.RangeRecordedSet(mockDb, models.MySQL, visit)
		if err2 != nil {
			cleanBuild = false
		} else if w2 {
			whole = true
		} else if mockDb != nil {
			// In-memory store without a disk RecordedSet: scan all staged
			// per-test, startup, and session mocks once per set key so another
			// test's recorded clear-text IDs stay guarded.
			if filt, fErr := mockDb.GetPerTestMocksInWindow(); fErr == nil {
				for _, m := range filt {
					if !addMySQLMockClearIDHashes(m, hashes, capLimit) {
						cleanBuild = false
						break
					}
				}
			}
			if cleanBuild {
				if stMocks, sErr := mockDb.GetStartupMocks(); sErr == nil {
					for _, m := range stMocks {
						if !addMySQLMockClearIDHashes(m, hashes, capLimit) {
							cleanBuild = false
							break
						}
					}
				}
			}
			if cleanBuild {
				if sesMocks, sErr := mockDb.GetSessionScopedMocks(); sErr == nil {
					for _, m := range sesMocks {
						if !addMySQLMockClearIDHashes(m, hashes, capLimit) {
							cleanBuild = false
							break
						}
					}
				}
			}
			whole = cleanBuild
		}
	}
	if !cleanBuild || !whole || (ctx != nil && ctx.Err() != nil) {
		return nil, false
	}
	return hashes, true
}

func getOrBuildMySQLMaskedClearIDHashes(ctx context.Context, mockDb integrations.MockMemDb) (map[[16]byte]struct{}, bool) {
	if mockDb == nil {
		return nil, false
	}
	if root := unwrapMySQLRootMockDb(mockDb); root != nil {
		mockDb = root
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	var st *mysqlMaskedClearIDState
	if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, kept := integrations.Keep(mockDb, mysqlMaskedClearIDSlot{}, func() any {
			return &mysqlMaskedClearIDState{}
		}); kept {
			st, _ = v.(*mysqlMaskedClearIDState)
		}
	}
	if st == nil {
		return buildMySQLMaskedClearIDHashes(ctx, mockDb, maxMySQLMaskedClearIDEntries)
	}
	for {
		curKey, curOK = mysqlKnownSetKey(mockDb)
		if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
			return buildMySQLMaskedClearIDHashes(ctx, mockDb, maxMySQLMaskedClearIDEntries)
		}
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			got := st.hashes
			st.mu.Unlock()
			return got, true
		}
		if st.failedKey == curKey {
			st.mu.Unlock()
			return nil, false
		}
		if waitCh := st.building; waitCh != nil {
			st.mu.Unlock()
			if ctx != nil {
				select {
				case <-waitCh:
				case <-ctx.Done():
					return nil, false
				}
			} else {
				<-waitCh
			}
			continue
		}
		ch := make(chan struct{})
		st.building = ch
		st.mu.Unlock()

		builtHashes, okBuilt := func() (map[[16]byte]struct{}, bool) {
			armRestage := false
			defer func() {
				st.mu.Lock()
				if st.building == ch {
					st.building = nil
				}
				st.mu.Unlock()
				close(ch)
				if armRestage {
					st.armWhenRestaged(mockDb)
				}
			}()
			hashes, ok := buildMySQLMaskedClearIDHashes(ctx, mockDb, maxMySQLMaskedClearIDEntries)
			ctxCanceled := ctx != nil && ctx.Err() != nil
			afterKey, afterOK := mysqlKnownSetKey(mockDb)
			sameGen := afterOK && afterKey == curKey && integrations.KeptGeneration(curKey)
			st.mu.Lock()
			if ok && !ctxCanceled && sameGen {
				st.hashes = hashes
				st.builtKey = curKey
				st.failedKey = 0
				st.built = true
				armRestage = true
			} else if !ctxCanceled && sameGen {
				st.failedKey = curKey
				armRestage = true
			}
			st.mu.Unlock()
			if ok && !ctxCanceled {
				return hashes, true
			}
			return nil, false
		}()
		return builtHashes, okBuilt
	}
}

func mysqlClearParamToString(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	if s, ok := maskedParamToString(v); ok {
		return s, true
	}
	switch x := v.(type) {
	case int:
		return strconv.Itoa(x), true
	case int8:
		return strconv.FormatInt(int64(x), 10), true
	case int16:
		return strconv.FormatInt(int64(x), 10), true
	case int32:
		return strconv.FormatInt(int64(x), 10), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case uint:
		return strconv.FormatUint(uint64(x), 10), true
	case uint8:
		return strconv.FormatUint(uint64(x), 10), true
	case uint16:
		return strconv.FormatUint(uint64(x), 10), true
	case uint32:
		return strconv.FormatUint(uint64(x), 10), true
	case uint64:
		return strconv.FormatUint(x, 10), true
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return "", false
	}
}

// pickMySQLMaskedOwnFallbackExec implements the shared bounded Tier (c)
// fallback for MySQL COM_STMT_EXECUTE after exact matching and delivered-fake
// diff matching miss inside an open test that has already received a masked
// dependency answer:
//   - Considers ONLY the open test's own unused recordings of the same prepared
//     statement (in recorded order, each at most once).
//   - Never touches another test's recording or outside recordings.
//   - Enforces the clear-text ID guard over all same-statement candidates
//     (including pruned session-shape recordings on large sets) via
//     integrations.SelectOwnMaskedShapeFallbackWithLookup (no field-name list):
//     any non-fake live parameter value recorded at that parameter slot in this
//     statement shape requires an own recording carrying that exact value;
//     values recorded nowhere (such as derived/cut values from a masked answer,
//     omitted SQL NULL parameters, or new app-made UUIDs) are served once in
//     recorded order.
//   - Emits the usual uncertain-answer notice when a fallback recording is used.
func pickMySQLMaskedOwnFallbackExec(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	sessionShapeSnap *mysqlOutsideSnapshot,
	testsOwn func(*models.Mock) bool,
	liveStmtQuery string,
	liveStatementParams int,
	req *mysql.Request,
) (*models.Mock, *models.UncertainAnswerNotice) {
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	if fakes == nil || !fakes.HasAny() || len(cands) == 0 || req == nil {
		return nil, nil
	}
	if integrations.IsOutsideTest(mockDb) {
		return nil, nil
	}
	liveExec, _ := req.Message.(*mysql.StmtExecutePacket)
	if liveExec == nil {
		return nil, nil
	}

	seenOwn := make(map[*models.Mock]struct{}, len(cands))
	var ownUnused []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLRequests) == 0 {
			continue
		}
		if _, dup := seenOwn[m]; dup {
			continue
		}
		seenOwn[m] = struct{}{}
		if testsOwn != nil && !testsOwn(m) {
			continue
		}
		if integrations.IsOutsideEveryTestRecording(mockDb, m) || integrations.MappedToOtherTest(mockDb, m.Name) {
			continue
		}
		if isMySQLMockServedInReplay(mockDb, m.Name) {
			continue
		}
		ownUnused = append(ownUnused, m)
	}
	if len(ownUnused) == 0 {
		return nil, nil
	}

	setHashes, setOK := getOrBuildMySQLMaskedClearIDHashes(ctx, mockDb)
	if !setOK {
		return nil, nil
	}

	extractFromMock := func(m *models.Mock) []integrations.ClearIDEntry {
		return extractMySQLExecClearEntriesFromMock(m, liveStatementParams)
	}

	liveEntries := extractMySQLExecClearEntries(liveExec, liveStatementParams)
	recorded := make(map[integrations.ClearIDEntry]struct{}, len(cands)*4)
	for _, m := range cands {
		for _, e := range extractFromMock(m) {
			if e.Field != "" && e.Value != "" {
				recorded[e] = struct{}{}
			}
		}
	}

	shapeKey := ""
	if liveStmtQuery != "" {
		stmtFold := foldKey(sqlStatementIdentity(liveStmtQuery))
		if stmtFold != "" {
			shapeKey = "exec:" + stmtFold
			if sessionShapeSnap != nil {
				singleMock, bucket := sessionShapeSnap.lookup(mysqlOutsideIdxExecute, keyExecute+stmtFold, nil)
				if singleMock != nil && len(bucket) == 0 {
					bucket = []*models.Mock{singleMock}
				}
				for _, m := range bucket {
					for _, e := range extractFromMock(m) {
						if e.Field != "" && e.Value != "" {
							recorded[e] = struct{}{}
						}
					}
				}
			}
		}
	}

	lookup := func(field, val string) bool {
		key := integrations.ClearIDEntry{Field: field, Value: val}
		if _, hit := recorded[key]; hit {
			return true
		}
		if shapeKey != "" && len(setHashes) > 0 {
			_, hit := setHashes[mysqlMaskedClearIDHash(shapeKey, field, val)]
			return hit
		}
		return false
	}

	picked, ok := integrations.SelectOwnMaskedShapeFallbackWithLookup(
		mockDb,
		liveEntries,
		ownUnused,
		lookup,
		extractMySQLClearEntriesFromMock,
	)
	if !ok || picked == nil {
		return nil, nil
	}
	return picked, &models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: picked.Name,
		Field:    sqlLogShape(liveStmtQuery),
		Reason:   integrations.UncertainReasonChangingValue,
	}
}

func extractMySQLExecClearEntries(pkt *mysql.StmtExecutePacket, liveStatementParams int) []integrations.ClearIDEntry {
	if pkt == nil || len(pkt.Parameters) == 0 {
		return nil
	}
	params := pkt.Parameters
	if liveStatementParams >= 0 {
		params = executeOwnParameters(pkt, liveStatementParams)
	}
	out := make([]integrations.ClearIDEntry, 0, len(params))
	for i, p := range params {
		if s, ok := mysqlClearParamToString(p.Value); ok && s != "" {
			out = append(out, integrations.ClearIDEntry{
				Field: fmt.Sprintf("body.parameters.%d.value", i),
				Value: s,
			})
		}
	}
	return out
}

func extractMySQLExecClearEntriesFromMock(m *models.Mock, liveStatementParams int) []integrations.ClearIDEntry {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	pkt, _ := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	return extractMySQLExecClearEntries(pkt, liveStatementParams)
}

// isStandaloneSQLNullAt reports whether sql[i:] starts with the standalone
// value literal NULL (case-insensitive, word-bounded, and not part of an
// IS NULL / IS NOT NULL predicate).
func isStandaloneSQLNullAt(sql string, i int) bool {
	if i+4 > len(sql) {
		return false
	}
	if i > 0 && isIdentByte(sql[i-1]) {
		return false
	}
	if !strings.EqualFold(sql[i:i+4], "NULL") {
		return false
	}
	if i+4 < len(sql) && isIdentByte(sql[i+4]) {
		return false
	}
	if precededBySQLKeywordFold(sql[:i], "IS") || precededBySQLKeywordFold(sql[:i], "NOT") {
		return false
	}
	return true
}

// maskSQLLiteralsIgnoringNull normalizes single-quoted literals, signed
// numeric literals, and standalone SQL NULL value literals to "?v" so
// COM_QUERY writes where a masked/derived field was left out as SQL NULL
// match the recorded statement shape only inside the bounded masked fallback.
func maskSQLLiteralsIgnoringNull(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			b.WriteString(sql[i:j])
			i = j
		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				b.WriteString("?v")
				i = j
				continue
			}
			b.WriteString(sql[i:j])
			i = j
		case c == '\'':
			i = scanQuoted(sql, i, '\'')
			b.WriteString("?v")
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				b.WriteString(sql[i:end])
				i = end
				continue
			}
			b.WriteString(sql[i:])
			i = len(sql)
		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString("?v")
			i = j
		case (c == 'N' || c == 'n') && isStandaloneSQLNullAt(sql, i):
			b.WriteString("?v")
			i += 4
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func sameQueryMaskIgnoringNullLiteral(recSQL, liveSQL string) bool {
	if recSQL == "" || liveSQL == "" {
		return false
	}
	if isSessionControlStatement(recSQL) || isSessionControlStatement(liveSQL) {
		return false
	}
	return maskSQLLiteralsIgnoringNull(recSQL) == maskSQLLiteralsIgnoringNull(liveSQL)
}

// pickMySQLMaskedOwnFallbackQuery implements the shared bounded Tier (c)
// fallback for MySQL COM_QUERY after exact matching and delivered-fake diff
// matching miss inside an open test that has already received a masked
// dependency answer.
func pickMySQLMaskedOwnFallbackQuery(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	sessionShapeSnap *mysqlOutsideSnapshot,
	testsOwn func(*models.Mock) bool,
	liveStatement string,
	req *mysql.Request,
) (*models.Mock, *models.UncertainAnswerNotice) {
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	if fakes == nil || !fakes.HasAny() || len(cands) == 0 || req == nil {
		return nil, nil
	}
	if integrations.IsOutsideTest(mockDb) {
		return nil, nil
	}
	liveQP, _ := req.Message.(*mysql.QueryPacket)
	if liveQP == nil || strings.TrimSpace(liveQP.Query) == "" {
		return nil, nil
	}

	seenOwn := make(map[*models.Mock]struct{}, len(cands))
	var ownUnused []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLRequests) == 0 {
			continue
		}
		if _, dup := seenOwn[m]; dup {
			continue
		}
		seenOwn[m] = struct{}{}
		if testsOwn != nil && !testsOwn(m) {
			continue
		}
		if integrations.IsOutsideEveryTestRecording(mockDb, m) || integrations.MappedToOtherTest(mockDb, m.Name) {
			continue
		}
		if isMySQLMockServedInReplay(mockDb, m.Name) {
			continue
		}
		ownUnused = append(ownUnused, m)
	}
	if len(ownUnused) == 0 {
		return nil, nil
	}

	setHashes, setOK := getOrBuildMySQLMaskedClearIDHashes(ctx, mockDb)
	if !setOK {
		return nil, nil
	}

	liveID := liveStatement
	if liveID == "" {
		liveID = sqlStatementIdentity(liveQP.Query)
	}
	liveEntries := extractMySQLQueryClearEntries(liveID)
	recorded := make(map[integrations.ClearIDEntry]struct{}, len(cands)*4)
	for _, m := range cands {
		for _, e := range extractMySQLQueryClearEntriesFromMock(m) {
			if e.Field != "" && e.Value != "" {
				recorded[e] = struct{}{}
			}
		}
	}

	shapeKey := ""
	if liveID != "" {
		nullMask := maskSQLLiteralsIgnoringNull(liveID)
		if nullMask != "" {
			shapeKey = "query:" + nullMask
			if sessionShapeSnap != nil {
				if idx := sessionShapeSnap.ensureQueryShapes(); idx != nil {
					for _, b := range idx.buckets {
						if b == nil || b.sampleSQL == "" {
							continue
						}
						if maskSQLLiteralsIgnoringNull(b.sampleSQL) != nullMask {
							continue
						}
						for _, m := range b.mocks {
							for _, e := range extractMySQLQueryClearEntriesFromMock(m) {
								if e.Field != "" && e.Value != "" {
									recorded[e] = struct{}{}
								}
							}
						}
					}
				}
			}
		}
	}

	lookup := func(field, val string) bool {
		key := integrations.ClearIDEntry{Field: field, Value: val}
		if _, hit := recorded[key]; hit {
			return true
		}
		if shapeKey != "" && len(setHashes) > 0 {
			_, hit := setHashes[mysqlMaskedClearIDHash(shapeKey, field, val)]
			return hit
		}
		return false
	}

	picked, ok := integrations.SelectOwnMaskedShapeFallbackWithLookup(
		mockDb,
		liveEntries,
		ownUnused,
		lookup,
		extractMySQLClearEntriesFromMock,
	)
	if !ok || picked == nil {
		return nil, nil
	}
	field := sqlLogShape(liveStatement)
	if field == "" {
		field = sqlLogShape(liveQP.Query)
	}
	return picked, &models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: picked.Name,
		Field:    field,
		Reason:   integrations.UncertainReasonChangingValue,
	}
}

// extractMySQLClearEntriesFromMock is the single shared ClearIDEntry reader
// for models.MySQL, used by BOTH the masked shape fallback
// (pickMySQLMaskedOwnFallbackExec / pickMySQLMaskedOwnFallbackQuery) and the
// learned-mark Rules 1 to 5 helper (newMySQLLearnedMarkContext in
// learned_mark_rules_mysql.go) so whole-shape repeat statistics cached per
// (store, setGen, models.MySQL) stay identical regardless of call order.
func extractMySQLClearEntriesFromMock(m *models.Mock) []integrations.ClearIDEntry {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	r0 := &m.Spec.MySQLRequests[0]
	if r0.Header == nil {
		return nil
	}
	switch r0.Header.Type {
	case comStmtExecute:
		pkt, _ := r0.Message.(*mysql.StmtExecutePacket)
		if pkt == nil {
			return nil
		}
		nParams := -1
		if q := r0.StoredQuery(); q != "" {
			if c := countSQLPlaceholders(sqlStatementIdentity(q)); c > 0 {
				nParams = c
			}
		}
		return extractMySQLExecClearEntries(pkt, nParams)
	case comQuery:
		qp, _ := r0.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil
		}
		return extractMySQLQueryClearEntries(sqlStatementIdentity(qp.Query))
	default:
		return nil
	}
}

func extractMySQLQueryClearEntriesFromMock(m *models.Mock) []integrations.ClearIDEntry {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	qp, _ := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
	if qp == nil {
		return nil
	}
	return extractMySQLQueryClearEntries(sqlStatementIdentity(qp.Query))
}

// extractMySQLQueryClearEntries scans SQL single-quoted string literals,
// signed numeric literals, and standalone SQL NULL value literals in
// positional order so same-shape COM_QUERY recordings keep slot indices
// aligned even when a field is left out as NULL.
func extractMySQLQueryClearEntries(query string) []integrations.ClearIDEntry {
	var out []integrations.ClearIDEntry
	idx := 0
	n := len(query)
	for i := 0; i < n; {
		c := query[i]
		switch {
		case c == '`':
			i = scanQuoted(query, i, '`')
		case c == '/' && i+1 < n && query[i+1] == '*':
			if closeAt := strings.Index(query[i+2:], "*/"); closeAt >= 0 {
				i = i + 2 + closeAt + 2
				continue
			}
			return out
		case c == '\'':
			j := i + 1
			var b strings.Builder
			for j < n {
				if query[j] == '\\' && j+1 < n {
					b.WriteByte(query[j+1])
					j += 2
					continue
				}
				if query[j] == '\'' {
					if j+1 < n && query[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(query[j])
				j++
			}
			val := b.String()
			if val != "" {
				out = append(out, integrations.ClearIDEntry{
					Field: fmt.Sprintf("body.query.literals.%d", idx),
					Value: val,
				})
			}
			idx++
			if j < n {
				i = j + 1
			} else {
				i = n
			}
		case isSignedNumericLiteralStart(query, i):
			j := scanSignedNumericLiteral(query, i)
			if j < n && isIdentByte(query[j]) {
				i++
				continue
			}
			out = append(out, integrations.ClearIDEntry{
				Field: fmt.Sprintf("body.query.literals.%d", idx),
				Value: query[i:j],
			})
			idx++
			i = j
		case (c == 'N' || c == 'n') && isStandaloneSQLNullAt(query, i):
			// Advance the positional literal slot without emitting a required
			// clear-text value so trailing clear literals stay slot-aligned.
			idx++
			i += 4
		default:
			i++
		}
	}
	return out
}

func mysqlMockPrecedesInOrder(a, b *models.Mock) bool {
	if a == nil || b == nil || a == b {
		return false
	}
	if a.TestModeInfo.SortOrder > 0 && b.TestModeInfo.SortOrder > 0 &&
		a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	if !a.Spec.ReqTimestampMock.Equal(b.Spec.ReqTimestampMock) {
		return a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock)
	}
	return a.Name < b.Name
}

// mysqlNoisePickHasEarlierMaskedOwnMock reports whether an open-test own mock
// fb chosen via auto-learned ReqBodyNoise should step aside to Case D
// (pickMySQLMaskedOwnFallback*) because an earlier unused own same-shape mock
// in cands precedes fb in recorded order and differs from live only on masked
// or delivered-fake-derived places (for example, auto-learned ReqBodyNoise
// recorded on derived last4 only on the final recording #5, leaving #1..#4
// unmarked).
func mysqlNoisePickHasEarlierMaskedOwnMock(
	mockDb integrations.MockMemDb,
	fb *models.Mock,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	userBodyNoise map[string][]string,
) bool {
	if mockDb == nil || fb == nil || len(cands) == 0 || req.Header == nil || integrations.IsOutsideTest(mockDb) {
		return false
	}
	if testsOwn != nil && !testsOwn(fb) {
		return false
	}
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	if fakes == nil || !fakes.HasAny() {
		return false
	}
	reqType := req.Header.Type
	if reqType != comStmtExecute && reqType != comQuery {
		return false
	}
	fnames := extractSQLValueFieldNames(liveSQL)
	var liveExec *mysql.StmtExecutePacket
	var liveParams []mysql.Parameter
	var liveShape *queryShape
	if reqType == comStmtExecute {
		liveExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if liveExec == nil {
			return false
		}
		liveParams = executeOwnParameters(liveExec, liveStatementParams)
	} else {
		liveShape = extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return false
		}
	}
	slotMaskedOrDerived := func(m *models.Mock, mockNC *util.NoiseChecker, field, colName, recVal, liveVal string) bool {
		if mysqlUserNoiseCoversClearField(userBodyNoise, reqType, field) {
			return false
		}
		if liveVal != "" && (fakes.ContainsLiveFake(liveVal) || fakes.IsDerivedFromLiveFake(liveVal)) {
			return true
		}
		if mockNC != nil {
			if recVal != "" && (mockNC.IsNoisy(recVal) || mockNC.IsNoisyWithin(recVal)) {
				return true
			}
			if liveVal != "" && (mockNC.IsNoisy(liveVal) || mockNC.IsNoisyWithin(liveVal)) {
				return true
			}
		}
		return mysqlRequestPlaceIsMaskedWithCol(m, field, colName, recVal)
	}
	for _, cand := range cands {
		if cand == nil || cand == fb || len(cand.Spec.MySQLRequests) == 0 {
			continue
		}
		if testsOwn != nil && !testsOwn(cand) {
			continue
		}
		if integrations.IsOutsideEveryTestRecording(mockDb, cand) || integrations.MappedToOtherTest(mockDb, cand.Name) {
			continue
		}
		if isMySQLMockServedInReplay(mockDb, cand.Name) {
			continue
		}
		if !mysqlMockPrecedesInOrder(cand, fb) {
			continue
		}
		candNC := mysqlMaskedNoiseChecker(cand)
		allDiffsMaskedOrFake := true
		sawDiff := false
		if reqType == comStmtExecute {
			var expExec *mysql.StmtExecutePacket
			for j := range cand.Spec.MySQLRequests {
				if ep, ok := cand.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					expExec = ep
					break
				}
			}
			if expExec == nil {
				continue
			}
			recParams := expExec.Parameters[:recordedAttributesFrom(expExec, liveExec, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			for k := range liveParams {
				rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
				ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
				if rOK && lOK {
					if rs == ls {
						continue
					}
					sawDiff = true
					colName := ""
					if k < len(fnames.paramCols) {
						colName = fnames.paramCols[k]
					}
					if !slotMaskedOrDerived(cand, candNC, fmt.Sprintf("body.parameters.%d.value", k), colName, rs, ls) {
						allDiffsMaskedOrFake = false
						break
					}
				} else if !paramValueEqual(recParams[k].Value, liveParams[k].Value, nil) {
					allDiffsMaskedOrFake = false
					break
				}
			}
		} else {
			var expQ *mysql.QueryPacket
			for j := range cand.Spec.MySQLRequests {
				if qp, ok := cand.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
					expQ = qp
					break
				}
			}
			if expQ == nil {
				continue
			}
			recShape := extractQueryShape(sqlStatementIdentity(expQ.Query))
			if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
				continue
			}
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				sawDiff = true
				colName := ""
				if k < len(fnames.litCols) {
					colName = fnames.litCols[k]
				}
				recLit := unquoteSQLLiteral(recShape.literals[k])
				liveLit := unquoteSQLLiteral(liveShape.literals[k])
				if !slotMaskedOrDerived(cand, candNC, fmt.Sprintf("body.query.literals.%d", k), colName, recLit, liveLit) {
					allDiffsMaskedOrFake = false
					break
				}
			}
		}
		if sawDiff && allDiffsMaskedOrFake {
			return true
		}
	}
	return false
}
