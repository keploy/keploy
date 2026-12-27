package replayer

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func resetMySQLWindowParsedCacheForTest() {
	mysqlWindowParsedMu.Lock()
	mysqlWindowParsedCache = make(map[string]mysqlWindowParsedKeys, 256)
	mysqlWindowParsedBytes = 0
	mysqlWindowParsedMu.Unlock()
}

func extractKeyWithPrefix(keys []string, prefix string) string {
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			return k
		}
	}
	return ""
}

// build200DMLParityPairs generates 200 diverse INSERT/UPDATE/DELETE/REPLACE
// statement pairs (recorded vs live with different literal values) covering
// strings, negative numbers, decimals, scientific notation (-1.5e3 vs 1.5e3),
// hex (0x... and X'...'), NULL, IN lists, multi-row VALUES, ON DUPLICATE KEY
// UPDATE, double quotes, backquotes (including ?n/?s inside identifiers), and
// SQL comments.
func build200DMLParityPairs() []struct {
	name string
	rec  string
	live string
} {
	type pair struct {
		name string
		rec  string
		live string
	}
	var out []pair
	add := func(name, rec, live string) {
		out = append(out, pair{name: name, rec: rec, live: live})
	}

	// 1-25: INSERT with strings, escapes, negative numbers, decimals, sci-notation
	for i := 0; i < 25; i++ {
		add(
			fmt.Sprintf("insert_basic_%02d", i),
			fmt.Sprintf("INSERT INTO orders_%d (id, note, amt, delta) VALUES (%d, 'rec''s msg %d', -1.5e3, -%d.%02d)", i, 100+i, i, i+1, i%99),
			fmt.Sprintf("INSERT INTO orders_%d (id, note, amt, delta) VALUES (%d, 'live\\\\val %d', 1.5e3, %d.%02d)", i, 9000+i, i+500, i+42, (i+7)%99),
		)
	}
	// 26-50: INSERT with hex (0x..., X'...'), bit (b'...'), NULL
	for i := 0; i < 25; i++ {
		add(
			fmt.Sprintf("insert_hex_null_%02d", i),
			fmt.Sprintf("INSERT INTO blobs_%d (id, raw_hex, str_hex, bits, opt) VALUES (%d, 0x%04x, X'%04x', b'0101', NULL)", i, i+1, 0x1000+i, 0xaa00+i),
			fmt.Sprintf("INSERT INTO blobs_%d (id, raw_hex, str_hex, bits, opt) VALUES (%d, 0x%04x, x'%04x', B'1010', NULL)", i, i+700, 0x2000+i, 0xbb00+i),
		)
	}
	// 51-75: INSERT multi-row VALUES + ON DUPLICATE KEY UPDATE
	for i := 0; i < 25; i++ {
		add(
			fmt.Sprintf("insert_multirow_odku_%02d", i),
			fmt.Sprintf("INSERT INTO ledger_%d (acct, seq, label, bal) VALUES (%d, -%d, 'a%d', 10.25), (%d, %d, 'b%d', -20.5) ON DUPLICATE KEY UPDATE bal = bal + %d, label = 'upd%d'", i, i+1, i+2, i, i+3, i+4, i, i+5, i),
			fmt.Sprintf("INSERT INTO ledger_%d (acct, seq, label, bal) VALUES (%d, %d, 'x%d', -1.5e2), (%d, -%d, 'y%d', 99.75) ON DUPLICATE KEY UPDATE bal = bal + -%d, label = 'new%d'", i, i+90, i+91, i, i+92, i+93, i, i+94, i),
		)
	}
	// 76-100: INSERT with backquoted ?n/?s identifiers, double quotes, comments
	for i := 0; i < 25; i++ {
		add(
			fmt.Sprintf("insert_quotes_comments_%02d", i),
			fmt.Sprintf("/* trace=%d */ INSERT INTO `tbl_?n_%d` (`col_?s`, `k``v`, `txt`) VALUES (%d, \"dq_?n_%d\", 'sq_%d') -- rec %d\n", i, i, i+1, i, i, i),
			fmt.Sprintf("# req %d\nINSERT INTO `tbl_?n_%d` (`col_?s`, `k``v`, `txt`) VALUES (-%d, \"dq_?s_%d\", 'other_%d') /* end */", i+99, i, i+500, i+500, i+500),
		)
	}
	// 101-135: UPDATE with WHERE IN lists, negative/decimal/hex/string/NULL, comments
	for i := 0; i < 35; i++ {
		add(
			fmt.Sprintf("update_in_mixed_%02d", i),
			fmt.Sprintf("UPDATE `items_?s_%d` SET price = -%d.5, tag = 'old_%d', flags = 0x%02x, deleted_at = NULL WHERE id IN (%d, %d, %d) AND status = 'open' /* u%d */", i, i+1, i, i+10, i+1, i+2, i+3, i),
			fmt.Sprintf("UPDATE `items_?s_%d` SET price = %d.75, tag = 'new_%d', flags = 0x%02x, deleted_at = NULL WHERE id IN (%d, -%d, %d) AND status = 'done' -- u%d\n", i, i+88, i+88, i+90, i+50, i+51, i+52, i),
		)
	}
	// 136-170: DELETE with IN lists, string/negative/decimal/double-quotes/backquotes
	for i := 0; i < 35; i++ {
		add(
			fmt.Sprintf("delete_complex_%02d", i),
			fmt.Sprintf("DELETE FROM `audit_?n_%d` WHERE tenant_id = %d AND code IN ('c%d', 'd%d') AND score >= -1.5e2 AND note != \"skip_%d\" AND extra IS NULL", i, i+1, i, i+1, i),
			fmt.Sprintf("DELETE FROM `audit_?n_%d` WHERE tenant_id = -%d AND code IN ('p%d', 'q%d') AND score >= 2.5e2 AND note != \"keep_%d\" AND extra IS NULL", i, i+400, i+400, i+401, i+400),
		)
	}
	// 171-200: REPLACE INTO with multi-row, hex, sci-notation, comments, backquotes
	for i := 0; i < 30; i++ {
		add(
			fmt.Sprintf("replace_mixed_%02d", i),
			fmt.Sprintf("/* r%d */ REPLACE INTO `cache_?s_%d` (`k_?n`, val, hash_v, exp) VALUES ('k%d', -%d.25, X'%04x', %d), ('m%d', 1.2e3, 0x%04x, -%d)", i, i, i, i+1, 0x1100+i, i+10, i, 0x2200+i, i+20),
			fmt.Sprintf("REPLACE INTO `cache_?s_%d` (`k_?n`, val, hash_v, exp) VALUES ('z%d', %d.75, x'%04x', -%d), ('w%d', -3.4e3, 0x%04x, %d) # r%d\n", i, i+77, i+78, 0x3300+i, i+79, i+80, 0x4400+i, i+81, i),
		)
	}

	res := make([]struct {
		name string
		rec  string
		live string
	}, len(out))
	for i, p := range out {
		res[i].name = p.name
		res[i].rec = p.rec
		res[i].live = p.live
	}
	return res
}

func TestMySQLWindowKeys_OneParse_5000InsertsSingleParse(t *testing.T) {
	querySigCache.Purge()
	resetMySQLWindowParsedCacheForTest()
	before := mysqlWindowParseCount.Load()

	var firstQS, firstQC string
	for i := 0; i < 5000; i++ {
		q := fmt.Sprintf("INSERT INTO events_log (id, user_id, msg, amount) VALUES (%d, %d, 'event-%d', -%d.5)", i+1, i+100, i, i+1)
		keys := mysqlQueryWindowKeys(q, true)
		qs := extractKeyWithPrefix(keys, winKeyQueryStruct)
		qc := extractKeyWithPrefix(keys, winKeyQueryCoarse)
		if qs == "" {
			t.Fatalf("iter %d: missing QS key", i)
		}
		if qc == "" {
			t.Fatalf("iter %d: missing QC key", i)
		}
		if i == 0 {
			firstQS, firstQC = qs, qc
		} else if qs != firstQS || qc != firstQC {
			t.Fatalf("iter %d: key drift: got (%s, %s), want (%s, %s)", i, qs, qc, firstQS, firstQC)
		}
	}

	if parses := mysqlWindowParseCount.Load() - before; parses != 1 {
		t.Fatalf("5,000 different INSERTs caused %d SQL parses (want 1)", parses)
	}
	if got := querySigCache.Len(); got != 0 {
		t.Fatalf("window key extraction populated judge querySigCache with %d entries (want 0)", got)
	}
	mysqlWindowParsedMu.RLock()
	cacheLen := len(mysqlWindowParsedCache)
	mysqlWindowParsedMu.RUnlock()
	if cacheLen != 1 {
		t.Fatalf("expected 1 cached masked entry for 5,000 INSERTs, got %d", cacheLen)
	}

	// 5,000 different unparseable statements must also parse exactly once
	// because parse errors are cached under the masked key.
	beforeErr := mysqlWindowParseCount.Load()
	for i := 0; i < 5000; i++ {
		bad := fmt.Sprintf("INSERT INTO broken_tbl @@@@ VALUES (%d, 'bad-%d')", i+1, i)
		_ = mysqlQueryWindowKeys(bad, true)
	}
	if parses := mysqlWindowParseCount.Load() - beforeErr; parses != 1 {
		t.Fatalf("5,000 unparseable INSERTs caused %d SQL parses (want 1 cached error)", parses)
	}

	// Live primary SELECT lookup (includeCoarse=false) must perform 0 SQL parses.
	beforeSel := mysqlWindowParseCount.Load()
	for i := 0; i < 1000; i++ {
		q := fmt.Sprintf("SELECT val FROM items WHERE id = %d AND tag = 't-%d'", i+1, i)
		_ = mysqlQueryWindowKeys(q, false)
	}
	if parses := mysqlWindowParseCount.Load() - beforeSel; parses != 0 {
		t.Fatalf("live primary SELECT lookup caused %d SQL parses (want 0)", parses)
	}

	// Disk ingest SELECT (includeCoarse=true) across 5,000 distinct literals = 1 parse.
	beforeSelIngest := mysqlWindowParseCount.Load()
	for i := 0; i < 5000; i++ {
		q := fmt.Sprintf("SELECT val FROM items WHERE id = %d AND tag = 't-%d'", i+1, i)
		keys := mysqlQueryWindowKeys(q, true)
		if extractKeyWithPrefix(keys, winKeyQueryCoarse) == "" {
			t.Fatalf("SELECT iter %d: missing QC key", i)
		}
	}
	if parses := mysqlWindowParseCount.Load() - beforeSelIngest; parses != 1 {
		t.Fatalf("5,000 different SELECTs on ingest caused %d SQL parses (want 1)", parses)
	}
}

func TestMySQLWindowKeys_OneParse_MaskEdgeCasesAndEvictionStability(t *testing.T) {
	// Backquoted ?n/?s and double-quoted ?n/?s must never be mangled.
	q := "INSERT INTO `t_?n` (`c_?s`, note) VALUES (-1.5e3, \"keep ?n and ?s\", 'mask me', .5)"
	masked := maskSQLForWindowParse(q)
	if !strings.Contains(masked, "`t_?n`") || !strings.Contains(masked, "`c_?s`") {
		t.Fatalf("backquoted ?n/?s altered in masked SQL: %s", masked)
	}
	if !strings.Contains(masked, "\"keep ?n and ?s\"") {
		t.Fatalf("double-quoted ?n/?s altered in masked SQL: %s", masked)
	}
	// Keyword directly abutting negative literal (THEN-1) must stay parseable.
	qCase := "UPDATE items SET score = CASE WHEN flag = 1 THEN-1 ELSE 1 END WHERE id = -42"
	mCase := maskSQLForWindowParse(qCase)
	if strings.Contains(mCase, "THEN1") {
		t.Fatalf("THEN-1 collapsed into identifier THEN1: %s", mCase)
	}
	if keys := mysqlQueryWindowKeys(qCase, true); extractKeyWithPrefix(keys, winKeyQueryStruct) == "" || extractKeyWithPrefix(keys, winKeyQueryCoarse) == "" {
		t.Fatalf("CASE THEN-1 failed to produce QS/QC keys: masked=%s keys=%v", mCase, keys)
	}

	// -1.5e3, 1.5e3, -.5, and .5 must produce identical QS and QC keys even across cache eviction.
	qNeg := "INSERT INTO prices (id, amt) VALUES (1, -1.5e3)"
	qPos := "INSERT INTO prices (id, amt) VALUES (2, 1.5e3)"
	qNegDot := "INSERT INTO prices (id, amt) VALUES (3, -.5)"
	qPosDot := "INSERT INTO prices (id, amt) VALUES (4, .5)"
	resetMySQLWindowParsedCacheForTest()
	kNeg := mysqlQueryWindowKeys(qNeg, true)
	resetMySQLWindowParsedCacheForTest()
	kPos := mysqlQueryWindowKeys(qPos, true)
	resetMySQLWindowParsedCacheForTest()
	kNegDot := mysqlQueryWindowKeys(qNegDot, true)
	resetMySQLWindowParsedCacheForTest()
	kPosDot := mysqlQueryWindowKeys(qPosDot, true)
	for name, got := range map[string][]string{"pos": kPos, "negDot": kNegDot, "posDot": kPosDot} {
		if extractKeyWithPrefix(kNeg, winKeyQueryStruct) != extractKeyWithPrefix(got, winKeyQueryStruct) {
			t.Fatalf("-1.5e3 vs %s QS mismatch across eviction: %v vs %v", name, kNeg, got)
		}
		if extractKeyWithPrefix(kNeg, winKeyQueryCoarse) != extractKeyWithPrefix(got, winKeyQueryCoarse) {
			t.Fatalf("-1.5e3 vs %s QC mismatch across eviction: %v vs %v", name, kNeg, got)
		}
	}
}

func TestMySQLWindowKeys_OneParse_ConcurrentRace(t *testing.T) {
	resetMySQLWindowParsedCacheForTest()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				q := fmt.Sprintf("INSERT INTO conc_%d (a, b) VALUES (%d, 'v-%d')", id%4, i, i)
				keys := mysqlQueryWindowKeys(q, true)
				if extractKeyWithPrefix(keys, winKeyQueryStruct) == "" || extractKeyWithPrefix(keys, winKeyQueryCoarse) == "" {
					t.Errorf("goroutine %d iter %d: empty keys", id, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestMySQLWindowKeys_OneParse_200DML_RecordedVsLiveParityAndNonEmpty(t *testing.T) {
	pairs := build200DMLParityPairs()
	if len(pairs) != 200 {
		t.Fatalf("precondition: want 200 DML pairs, got %d", len(pairs))
	}

	for _, tc := range pairs {
		recID := sqlStatementIdentity(tc.rec)
		liveID := sqlStatementIdentity(tc.live)

		wantNonEmpty := false
		if sig, err := getQueryStructureCached(recID); err == nil && sig != "" {
			wantNonEmpty = true
		}

		recQKeys := mysqlQueryWindowKeys(tc.rec, true)
		liveQKeys := mysqlQueryWindowKeys(tc.live, true)
		recQS := extractKeyWithPrefix(recQKeys, winKeyQueryStruct)
		liveQS := extractKeyWithPrefix(liveQKeys, winKeyQueryStruct)
		recQC := extractKeyWithPrefix(recQKeys, winKeyQueryCoarse)
		liveQC := extractKeyWithPrefix(liveQKeys, winKeyQueryCoarse)

		if wantNonEmpty && recQS == "" {
			t.Fatalf("%s (COM_QUERY): rec QS is empty where getQueryStructureCached is non-empty\nrec: %s", tc.name, tc.rec)
		}
		if wantNonEmpty && liveQS == "" {
			t.Fatalf("%s (COM_QUERY): live QS is empty where getQueryStructureCached is non-empty\nlive: %s", tc.name, tc.live)
		}
		if recQS != liveQS {
			t.Fatalf("%s (COM_QUERY): QS mismatch between recorded and live values\nrec:  %s\nlive: %s\nrecQS:  %s\nliveQS: %s", tc.name, tc.rec, tc.live, recQS, liveQS)
		}
		if recQC == "" || recQC != liveQC {
			t.Fatalf("%s (COM_QUERY): QC mismatch or empty\nrecQC:  %s\nliveQC: %s", tc.name, recQC, liveQC)
		}

		// Prepared COM_STMT_EXECUTE parity too.
		recEKeys := mysqlExecWindowKeys(tc.rec, true)
		liveEKeys := mysqlExecWindowKeys(tc.live, true)
		recES := extractKeyWithPrefix(recEKeys, winKeyExecStruct)
		liveES := extractKeyWithPrefix(liveEKeys, winKeyExecStruct)
		recEC := extractKeyWithPrefix(recEKeys, winKeyExecCoarse)
		liveEC := extractKeyWithPrefix(liveEKeys, winKeyExecCoarse)

		if wantNonEmpty && (recES == "" || liveES == "") {
			t.Fatalf("%s (COM_STMT_EXECUTE): ES empty where getQueryStructureCached is non-empty", tc.name)
		}
		if recES != liveES {
			t.Fatalf("%s (COM_STMT_EXECUTE): ES mismatch\nrecES:  %s\nliveES: %s", tc.name, recES, liveES)
		}
		if recEC == "" || recEC != liveEC {
			t.Fatalf("%s (COM_STMT_EXECUTE): EC mismatch or empty\nrecEC:  %s\nliveEC: %s", tc.name, recEC, liveEC)
		}

		// Double-check liveID also has non-empty structure if raw parser parses it.
		if sig, err := getQueryStructureCached(liveID); err == nil && sig != "" && liveQS == "" {
			t.Fatalf("%s: live QS empty while raw live parses", tc.name)
		}
	}
}
