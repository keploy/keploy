package replayer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

func TestStrictOpt_ReadsQueryAttributesZeroAllocAndUnicode(t *testing.T) {
	if !readsQueryAttributes("SELECT mysql_query_attribute_string('trace_id')") {
		t.Fatalf("expected mysql_query_attribute_string to be detected")
	}
	if !readsQueryAttributes("SELECT MYSQL_QUERY_ATTRIBUTE_STRING('café-日本語-🚀')") {
		t.Fatalf("expected uppercase + UTF-8 query attribute call to be detected")
	}
	if readsQueryAttributes("SELECT payload FROM orders WHERE note = 'café \"quoted\" 日本語 🚀'") {
		t.Fatalf("unexpected positive on normal UTF-8 query")
	}
	big := "SELECT '" + strings.Repeat("café-日本語-🚀-acme-corp-", 10000) + "'"
	allocs := testing.AllocsPerRun(5, func() {
		if readsQueryAttributes(big) {
			t.Fatalf("unexpected positive on large UTF-8 query")
		}
	})
	if allocs > 0 {
		t.Fatalf("readsQueryAttributes allocated %.1f times on large UTF-8 query, want 0", allocs)
	}
}

func TestStrictOpt_StripInertSQLCommentsLazyCopy(t *testing.T) {
	// Realistic payload with hyphens and slashes inside string literals must not allocate a copy.
	q := "INSERT INTO events(body) VALUES ('{\"tenant\":\"acme-corp\",\"path\":\"/a/b/c\",\"note\":\"-- not a comment /* nope */ café 🚀\"}')"
	if got := stripInertSQLComments(q); got != q {
		t.Fatalf("stripInertSQLComments altered quoted SQL:\n got=%s\nwant=%s", got, q)
	}
	allocs := testing.AllocsPerRun(5, func() {
		_ = stripInertSQLComments(q)
	})
	if allocs > 0 {
		t.Fatalf("stripInertSQLComments allocated %.1f times when no comments present, want 0", allocs)
	}
	// Real comment must still be stripped cleanly.
	withComment := "SELECT /* trace=123 */ id FROM orders WHERE tenant = 'acme-corp'"
	got := stripInertSQLComments(withComment)
	if strings.Contains(got, "trace=123") {
		t.Fatalf("expected inert block comment to be stripped, got %q", got)
	}
}

func TestStrictOpt_QueryIndexKeyLargeStatementOneByteDistinct(t *testing.T) {
	big := "INSERT INTO blob_store(body) VALUES ('" + string(bytes.Repeat([]byte("acme-corp-café-日本語-🚀-0123456789abcdef\n"), 512)) + "')"
	if len(big) <= queryIndexKeyMaxRaw {
		t.Fatalf("test fixture must exceed queryIndexKeyMaxRaw (%d), got %d", queryIndexKeyMaxRaw, len(big))
	}
	baseKey := queryIndexKey(big)
	if len(baseKey) > 64 {
		t.Fatalf("expected compact hashed key for large statement, got len=%d", len(baseKey))
	}
	for _, pos := range []int{40, len(big) / 2, len(big) - 5} {
		b := []byte(big)
		b[pos] ^= 0x01
		if queryIndexKey(string(b)) == baseKey {
			t.Fatalf("expected distinct queryIndexKey for 1-byte flip at pos=%d", pos)
		}
	}
}

func TestStrictOpt_MaskedLiteralsEqualAndIsDMLParity(t *testing.T) {
	samples := []string{
		"SELECT payload FROM pool_orders_0 WHERE tenant = 'acme-corp' AND id = 42 AND price = 3.14e2",
		"SELECT payload FROM pool_orders_17 WHERE tenant = 'other' AND id = 99",
		"INSERT INTO events(`id`, \"col\") VALUES (0x1f, 'café ''quoted'' \\' 日本語 🚀')",
		"UPDATE orders SET count = 123 WHERE utf8mb4 = 'ok'",
		"DELETE FROM sessions WHERE id = 7",
		"REPLACE INTO kv(k, v) VALUES ('a', 'b')",
		"/*+ HINT */ SELECT 1",
		"   \t\nSELECT 1",
		"-- insert",
		"--foo\nINSERT INTO t VALUES (1)",
		"SELECT 'unterminated",
	}
	for _, s := range samples {
		if got, want := isDMLIdentity(s), sqlparser.IsDML(s); got != want {
			t.Fatalf("isDMLIdentity(%q) = %v, want %v", s, got, want)
		}
		masked := maskSQLLiterals(s)
		if !maskedLiteralsEqual(s, masked) {
			t.Fatalf("maskedLiteralsEqual(%q, %q) = false, want true", s, masked)
		}
		if maskedLiteralsEqual(s, masked+"x") {
			t.Fatalf("maskedLiteralsEqual matched extra trailing byte for %q", s)
		}
	}
	target := maskSQLLiterals(samples[0])
	allocs := testing.AllocsPerRun(5, func() {
		if maskedLiteralsEqual(samples[1], target) {
			t.Fatalf("expected mismatch between pool_orders_17 and pool_orders_0")
		}
		if !maskedLiteralsEqual(samples[0], target) {
			t.Fatalf("expected exact masked match")
		}
	})
	if allocs > 0 {
		t.Fatalf("maskedLiteralsEqual allocated %.1f times, want 0", allocs)
	}
}

func TestStrictOpt_ExecuteParamKeyCrossTypeAndSkipSentinel(t *testing.T) {
	stmt := foldKey("SELECT v FROM t WHERE id = ? AND price = ?")
	kInt, ok1 := executeParamKey(stmt, []mysql.Parameter{{Value: int64(5)}, {Value: float32(9.99)}})
	kFlt, ok2 := executeParamKey(stmt, []mysql.Parameter{{Value: float64(5.0)}, {Value: float64(9.99)}})
	if !ok1 || !ok2 || kInt != kFlt {
		t.Fatalf("cross-type numeric param keys must match: ok=(%v,%v) kInt=%q kFlt=%q", ok1, ok2, kInt, kFlt)
	}
	kStr, ok3 := executeParamKey(stmt, []mysql.Parameter{{Value: "5"}, {Value: float64(9.99)}})
	if !ok3 || kStr == kInt {
		t.Fatalf("string vs numeric param keys must stay distinct")
	}
	noisyMock := &models.Mock{
		Kind:  models.MySQL,
		Noise: []string{"body.parameters.0"},
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: "x"}}},
				},
			}},
		},
	}
	keys := executeParamKeys(noisyMock)
	wantSkip := executeParamSkipKey(foldKey("SELECT v FROM t WHERE id = ?"))
	if len(keys) != 1 || keys[0] != wantSkip {
		t.Fatalf("noisy mock executeParamKeys = %v, want [%q]", keys, wantSkip)
	}

	// Double-rounding boundary (>2^53): int64(576460855382638591) equals
	// float64(576460855382638592.0) under paramValueEqual, but float32(x) !=
	// float32(float64(x)), so execParamsHash must refuse and file under skip.
	const dblRoundInt = int64(576460855382638591)
	if _, ok := execParamsHash([]mysql.Parameter{{Value: dblRoundInt}}); ok {
		t.Fatalf("expected execParamsHash to refuse double-rounding int64 %d", dblRoundInt)
	}
	dblMock := &models.Mock{
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: dblRoundInt}}},
				},
			}},
		},
	}
	if got := executeParamKeys(dblMock); len(got) != 1 || got[0] != wantSkip {
		t.Fatalf("double-rounding int64 mock executeParamKeys = %v, want [%q]", got, wantSkip)
	}

	// Runtime learned ReqBodyNoise / Clocks must keep the exact same hashed
	// index key so mutating learned noise does not trigger index rebuilds.
	clockMock := &models.Mock{
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqBodyNoise: map[string][]string{"body.parameters.0": {}},
			Clocks:       map[string]models.ClockOffset{"body.parameters.0.value": {}},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: "x"}}},
				},
			}},
		},
	}
	wantExactKey, _ := executeParamKey(foldKey("SELECT v FROM t WHERE id = ?"), []mysql.Parameter{{Value: "x"}})
	if got := executeParamKeys(clockMock); len(got) != 1 || got[0] != wantExactKey {
		t.Fatalf("learned-noise mock executeParamKeys = %v, want [%q]", got, wantExactKey)
	}
	if len(wantExactKey) > 64 {
		t.Fatalf("executeParamKey len = %d, want compact 128-bit hashed key <= 64 bytes", len(wantExactKey))
	}
}

func TestStrictOpt_MatchCommandCancelledCtxDoesNotMatch(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	recMock := &models.Mock{
		Name: "mock-mysql-cancel-1",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recTime,
			ResTimestampMock: recTime.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
					Message: &mysql.QueryPacket{
						Query: "SELECT id FROM orders WHERE code = 'exact-1'",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}
	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "SELECT id FROM orders WHERE code = 'exact-1'",
			},
		},
	}

	// Control: live ctx matches cleanly.
	dbLive := &fakeMockDb{perTest: []*models.Mock{recMock}}
	if resp, ok, _, err := matchCommand(context.Background(), zap.NewNop(), liveReq, dbLive, newDecodeCtx(), nil, nil); err != nil || !ok || resp == nil {
		t.Fatalf("control: expected live ctx matchCommand to succeed, got resp=%v ok=%v err=%v", resp, ok, err)
	}

	// Cancelled ctx must refuse fail-closed with context.Canceled.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	dbCancel := &fakeMockDb{perTest: []*models.Mock{recMock}}
	if resp, ok, _, err := matchCommand(cancelCtx, zap.NewNop(), liveReq, dbCancel, newDecodeCtx(), nil, nil); !errors.Is(err, context.Canceled) || ok || resp != nil {
		t.Fatalf("cancelled ctx matchCommand = (resp=%v, ok=%v, err=%v), want (nil, false, context.Canceled)", resp, ok, err)
	}

	// Mid-call cancel between candidate choice and updateMock must NOT consume.
	midCtx, midCancel := context.WithCancel(context.Background())
	dbMid := &cancelAfterReadMockDb{fakeMockDb: &fakeMockDb{perTest: []*models.Mock{recMock}}, cancel: midCancel}
	if resp, ok, _, err := matchCommand(midCtx, zap.NewNop(), liveReq, dbMid, newDecodeCtx(), nil, nil); !errors.Is(err, context.Canceled) || ok || resp != nil {
		t.Fatalf("mid-call cancelled ctx matchCommand = (resp=%v, ok=%v, err=%v), want (nil, false, context.Canceled)", resp, ok, err)
	}
	if !dbMid.cancelled {
		t.Fatalf("mid-call cancel hook did not fire during candidate read")
	}
	if dbMid.consumed != 0 {
		t.Fatalf("mid-call cancelled ctx consumed %d mocks, want 0", dbMid.consumed)
	}
}

type cancelAfterReadMockDb struct {
	*fakeMockDb
	cancel    context.CancelFunc
	cancelled bool
	consumed  int
}

func (d *cancelAfterReadMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	mocks, err := d.fakeMockDb.GetPerTestMocksInWindow()
	if d.cancel != nil && !d.cancelled {
		d.cancelled = true
		d.cancel()
	}
	return mocks, err
}

func (d *cancelAfterReadMockDb) DeleteFilteredMock(m models.Mock) bool {
	d.consumed++
	return d.fakeMockDb.DeleteFilteredMock(m)
}

func (d *cancelAfterReadMockDb) MarkMockAsUsed(m models.Mock) bool {
	d.consumed++
	return d.fakeMockDb.MarkMockAsUsed(m)
}

func TestStrictOpt_ExecuteParamKeysSkipsUnnamedTrailingQueryAttributeAndLegacy(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"plain placeholder", "SELECT v FROM t WHERE id = ?"},
		{"question mark in single-quoted literal", "SELECT v FROM faq WHERE title = 'why?' AND id = ?"},
		{"question mark in backticked identifier", "SELECT `col?` FROM faq WHERE id = ?"},
		{"executable comment with question mark", "SELECT /*! 'a?' */ v FROM faq WHERE id = ?"},
		{"vertical-tab line comment with question mark", "SELECT v FROM faq --\v?\n WHERE id = ?"},
		{"form-feed line comment with question mark", "SELECT v FROM faq --\f?\n WHERE id = ?"},
		{"backslash inside query conservative skip", "SELECT v FROM faq WHERE note = 'a\\' AND id = ?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Name: "mock-unnamed-attr",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: comStmtExecute},
							Message: &mysql.StmtExecutePacket{
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Value: int64(42), Name: ""},
									{Value: "extra-attr", Name: ""},
								},
							},
							Meta: map[string]string{mysql.MetaQuery: tc.sql},
						},
					}},
				},
			}
			keys := executeParamKeys(m)
			wantSkip := executeParamSkipKey(foldKey(sqlStatementIdentity(tc.sql)))
			if len(keys) != 1 || keys[0] != wantSkip {
				t.Fatalf("executeParamKeys(%q) = %v, want [%q]", tc.sql, keys, wantSkip)
			}
		})
	}

	// Legacy recording (NewParamsBindFlag=0, FieldTypeString without type info)
	// must route to keyExecuteParamSkip so executeIndex/full matching handles it.
	legacySQL := "SELECT v FROM legacy_tbl WHERE id = ?"
	legacyMock := &models.Mock{
		Name: "mock-legacy-exec",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: comStmtExecute},
					Message: &mysql.StmtExecutePacket{
						NewParamsBindFlag: 0,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "42"},
						},
					},
					Meta: map[string]string{mysql.MetaQuery: legacySQL},
				},
			}},
		},
	}
	wantLegacySkip := executeParamSkipKey(foldKey(sqlStatementIdentity(legacySQL)))
	if keys := executeParamKeys(legacyMock); len(keys) != 1 || keys[0] != wantLegacySkip {
		t.Fatalf("executeParamKeys(legacyRecorded) = %v, want [%q]", keys, wantLegacySkip)
	}
}

// TestStrictOpt_DifferentialHelpers_1000Samples verifies exact parity across
// 1,000 randomized SQL inputs between every streaming/fast helper and its
// reference implementation.
func TestStrictOpt_DifferentialHelpers_1000Samples(t *testing.T) {
	// Eager-builder reference for stripInertSQLComments (original implementation).
	stripInertRef := func(sql string) string {
		if !strings.ContainsAny(sql, "/-#") {
			return strings.TrimSpace(sql)
		}
		var b strings.Builder
		b.Grow(len(sql))
		writeGap := func() {
			out := b.String()
			if len(out) > 0 && !strings.ContainsRune(sqlWhitespace, rune(out[len(out)-1])) {
				b.WriteByte(' ')
			}
		}
		for i := 0; i < len(sql); {
			c := sql[i]
			switch {
			case c == '\'' || c == '"' || c == '`':
				j := i + 1
				for j < len(sql) {
					if sql[j] == '\\' && c != '`' {
						j += 2
						continue
					}
					if sql[j] == c {
						if j+1 < len(sql) && sql[j+1] == c {
							j += 2
							continue
						}
						j++
						break
					}
					j++
				}
				if j > len(sql) {
					j = len(sql)
				}
				b.WriteString(sql[i:j])
				i = j
			case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
				if i+2 < len(sql) && (sql[i+2] == '!' || sql[i+2] == '+') {
					if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
						end := i + 2 + closeAt + 2
						b.WriteString(sql[i:end])
						i = end
						continue
					}
					b.WriteString(sql[i:])
					i = len(sql)
					continue
				}
				closeAt := strings.Index(sql[i+2:], "*/")
				if closeAt < 0 {
					b.WriteString(sql[i:])
					i = len(sql)
					continue
				}
				i = i + 2 + closeAt + 2
				writeGap()
				i = skipSQLWhitespace(sql, i)
			case isLineCommentAt(sql, i):
				if nl := strings.IndexByte(sql[i:], '\n'); nl >= 0 {
					i += nl + 1
				} else {
					i = len(sql)
				}
				writeGap()
				i = skipSQLWhitespace(sql, i)
			default:
				b.WriteByte(c)
				i++
			}
		}
		return strings.TrimSpace(b.String())
	}

	rng := rand.New(rand.NewSource(20261224))
	prefixes := []string{"", "  ", "\t\n", "/* c */ ", "/*!50000 ", "-- note\n", "# hash\n", "İ", "SELECT ", "select ", "INSERT ", "UPDATE ", "DELETE ", "REPLACE ", "WITH ", "SHOW ", "DO ", "EXPLAIN "}
	bodies := []string{
		"a FROM t WHERE id = %d AND name = '%s'",
		"`col?` FROM t WHERE note = 'why?' AND k = %d",
		"mysql_query_attribute_string('k') FROM t WHERE id = %d",
		"MYSQL_QUERY_ATTRİBUTE_STRİNG('k') FROM t WHERE id = %d",
		"1 /* trace=%d */ + %d -- tail %s\n",
		"INTO t VALUES (%d, '%s', %d.%d)",
		"t SET a = '%s', b = %d WHERE c = 'O''Brien' AND d = %d",
	}
	words := []string{"alice", "bob", "café", "日本語", "O''Brien", "/* not comment */", "-- not comment", "why?"}

	for i := 0; i < 1000; i++ {
		p := prefixes[rng.Intn(len(prefixes))]
		b := bodies[rng.Intn(len(bodies))]
		w := words[rng.Intn(len(words))]
		var q string
		switch strings.Count(b, "%") {
		case 1:
			q = p + fmt.Sprintf(b, rng.Intn(10000))
		case 2:
			q = p + fmt.Sprintf(b, rng.Intn(10000), w)
		case 3:
			if strings.Contains(b, "SET") {
				q = p + fmt.Sprintf(b, w, rng.Intn(10000), rng.Intn(10000))
			} else {
				q = p + fmt.Sprintf(b, rng.Intn(10000), rng.Intn(10000), w)
			}
		default:
			q = p + fmt.Sprintf(b, rng.Intn(10000), w, rng.Intn(100), rng.Intn(100))
		}

		// 1. isDMLIdentity vs sqlparser.IsDML
		if got, want := isDMLIdentity(q), sqlparser.IsDML(q); got != want {
			t.Fatalf("sample %d: isDMLIdentity(%q)=%v, sqlparser.IsDML=%v", i, q, got, want)
		}
		// 2. maskedLiteralsEqual vs maskSQLLiterals
		masked := maskSQLLiterals(q)
		if !maskedLiteralsEqual(q, masked) {
			t.Fatalf("sample %d: maskedLiteralsEqual(%q, %q) = false, want true", i, q, masked)
		}
		other := q + " AND z = 99999"
		if got, want := maskedLiteralsEqual(other, masked), maskSQLLiterals(other) == masked; got != want {
			t.Fatalf("sample %d: maskedLiteralsEqual mismatch on mutated query: got=%v want=%v", i, got, want)
		}
		// 3. readsQueryAttributes vs strings.Contains(strings.ToLower(q), attributeFunction)
		if got, want := readsQueryAttributes(q), strings.Contains(strings.ToLower(q), attributeFunction); got != want {
			t.Fatalf("sample %d: readsQueryAttributes(%q)=%v, want %v", i, q, got, want)
		}
		// 4. stripInertSQLComments vs eager-builder reference
		if got, want := stripInertSQLComments(q), stripInertRef(q); got != want {
			t.Fatalf("sample %d: stripInertSQLComments(%q)=%q, ref=%q", i, q, got, want)
		}
	}
}

// TestStrictOpt_LostStatementsPrefixMin_1000Samples compares production
// buildPrepEvidenceIndex + findLost (match.go) directly against the original
// O(N*M) reference loop across 1,000 randomized pools including zero
// timestamps, duplicate statement IDs, multi-request mocks, and handshakes.
func TestStrictOpt_LostStatementsPrefixMin_1000Samples(t *testing.T) {
	rng := rand.New(rand.NewSource(20261225))
	base := time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)
	conns := []string{"c1", "c2", "c3"}

	precedesRef := func(a, b time.Time) bool {
		return a.IsZero() || b.IsZero() || !a.After(b)
	}

	for sample := 0; sample < 1000; sample++ {
		nPreps := rng.Intn(12)
		nUnknown := 1 + rng.Intn(8)
		var pool []*models.Mock
		preparedOn := map[string][]preparedAt{}
		handshakeAt := map[string]time.Time{}

		// Generate random config handshakes per conn.
		for _, c := range conns {
			if rng.Intn(5) == 0 {
				var ht time.Time
				if rng.Intn(4) != 0 {
					ht = base.Add(time.Duration(rng.Intn(20)) * time.Second)
				}
				pool = append(pool, &models.Mock{
					Name: fmt.Sprintf("hs-%s-%d", c, sample),
					Kind: models.MySQL,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "config", "connID": c},
						ReqTimestampMock: ht,
					},
				})
				if at, seen := handshakeAt[c]; !seen || ht.Before(at) {
					handshakeAt[c] = ht
				}
			}
		}
		// Generate random COM_STMT_PREPARE mocks (with duplicate IDs and zero timestamps).
		for i := 0; i < nPreps; i++ {
			c := conns[rng.Intn(len(conns))]
			id := uint32(1 + rng.Intn(6))
			var at time.Time
			if rng.Intn(4) != 0 {
				at = base.Add(time.Duration(rng.Intn(20)) * time.Second)
			}
			pool = append(pool, &models.Mock{
				Name: fmt.Sprintf("prep-%d-%d", sample, i),
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "connID": c},
					ReqTimestampMock: at,
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
							Message: &mysql.StmtPreparePacket{Query: fmt.Sprintf("SELECT %d FROM t WHERE id = ?", i)},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
							Message: &mysql.StmtPrepareOkPacket{StatementID: id},
						},
					}},
				},
			})
			preparedOn[c] = append(preparedOn[c], preparedAt{id: id, at: at})
		}

		// Generate unknown unnamed COM_STMT_EXECUTE mocks with 1-3 requests each.
		unknownMocks := make([]*models.Mock, nUnknown)
		type unkMeta struct {
			conn string
			at   time.Time
			ids  []uint32
		}
		unkList := make([]unkMeta, nUnknown)
		for i := 0; i < nUnknown; i++ {
			c := conns[rng.Intn(len(conns))]
			var at time.Time
			if rng.Intn(5) != 0 {
				at = base.Add(time.Duration(rng.Intn(20)) * time.Second)
			}
			nReqs := 1 + rng.Intn(3)
			reqs := make([]mysql.Request, nReqs)
			ids := make([]uint32, nReqs)
			for j := 0; j < nReqs; j++ {
				ids[j] = uint32(1 + rng.Intn(7))
				reqs[j] = mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
						Message: &mysql.StmtExecutePacket{StatementID: ids[j]},
					},
				}
			}
			unknownMocks[i] = &models.Mock{
				Name: fmt.Sprintf("unk-%d-%d", sample, i),
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "connID": c},
					ReqTimestampMock: at,
					MySQLRequests:    reqs,
				},
			}
			unkList[i] = unkMeta{conn: c, at: at, ids: ids}
		}

		// Reference O(N*M) scan.
		var want []string
		for idx, u := range unkList {
			if at, ok := handshakeAt[u.conn]; ok && precedesRef(at, u.at) {
				want = append(want, unknownMocks[idx].Name)
				continue
			}
			lost := false
			for _, id := range u.ids {
				for _, p := range preparedOn[u.conn] {
					if p.id < id && precedesRef(p.at, u.at) {
						lost = true
						break
					}
				}
				if lost {
					break
				}
			}
			if lost {
				want = append(want, unknownMocks[idx].Name)
			}
		}

		// Production O(N log N) buildPrepEvidenceIndex + findLost from match.go.
		ev, err := buildPrepEvidenceIndex(context.Background(), pool)
		if err != nil {
			t.Fatalf("sample %d: buildPrepEvidenceIndex err=%v", sample, err)
		}
		gotMocks, err := ev.findLost(context.Background(), unknownMocks)
		if err != nil {
			t.Fatalf("sample %d: findLost err=%v", sample, err)
		}
		got := make([]string, len(gotMocks))
		for i, m := range gotMocks {
			got[i] = m.Name
		}

		if len(got) != len(want) {
			t.Fatalf("sample %d: lost mocks got=%v want=%v", sample, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("sample %d: lost[%d] got=%v want=%v", sample, i, got, want)
			}
		}
	}
}
