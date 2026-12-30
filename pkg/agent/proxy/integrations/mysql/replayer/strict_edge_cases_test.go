package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func okInfo(resp *mysql.Response) string {
	if resp == nil {
		return ""
	}
	if resp.Payload != "" {
		return resp.Payload
	}
	if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
		return okp.Info
	}
	return ""
}

func makeExactTestMySQLManager(t *testing.T, testName string, filtered, unfiltered, own []*models.Mock, winStart, winEnd time.Time, appNow time.Time) *proxy.MockManager {
	t.Helper()
	all := make([]*models.Mock, 0, len(filtered)+len(unfiltered))
	seen := make(map[*models.Mock]struct{}, len(filtered)+len(unfiltered))
	for _, m := range filtered {
		if m != nil {
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				all = append(all, m)
			}
		}
	}
	for _, m := range unfiltered {
		if m != nil {
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				all = append(all, m)
			}
		}
	}
	mm := makeFilledExactMySQLManager(t, testName, all, own, winStart, winEnd)
	if len(filtered) > 0 {
		mm.SetMocksWithWindow(filtered, unfiltered, winStart, winEnd)
		mm.ServeExactTest(testName, own)
	}
	if !appNow.IsZero() {
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return appNow, true })
	}
	return mm
}

func mkTestMySQLQueryMock(t *testing.T, name, query, payload string, recAt time.Time, meta map[string]string, noise []string) *models.Mock {
	t.Helper()
	m := map[string]string{"type": "mocks", "connID": "c1"}
	for k, v := range meta {
		m[k] = v
	}
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata: m,
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
				},
				Payload: payload,
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	})
}

func mkTestMySQLPrepareMock(t *testing.T, name, query string, colCount uint16, recAt time.Time) *models.Mock {
	t.Helper()
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: 1, NumColumns: colCount},
				},
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	})
}

func mkTestMySQLExecMock(t *testing.T, name, sqlText string, params []mysql.Parameter, payload string, recAt time.Time, noise []string) *models.Mock {
	t.Helper()
	execReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID: 1,
				Parameters:  params,
			},
		},
	}
	execReq.SetStoredQuery(sqlText)
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata:      map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{execReq},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
				},
				Payload: payload,
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	})
}

func liveTestQueryReq(query string) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Query: query},
	}}
}

func liveTestPrepareReq(query string) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_STMT_PREPARE"},
		Message: &mysql.StmtPreparePacket{Query: query},
	}}
}

func liveTestExecReq(stmtID uint32, params []mysql.Parameter) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			StatementID: stmtID,
			Parameters:  params,
		},
	}}
}

// TestMySQL_BinarySendLongDataAndChunkSplit verifies binary COM_STMT_SEND_LONG_DATA
// chunks (PDF 1-chunk, PDF 3-chunk, UTF-8 split mid-character, re-chunked sizes)
// are UNCLEAR (equal bytes first, then first unused chunk of that ParameterID in
// recorded order, one notice per set), while differing ParameterID and plain-word
// UTF-8 diffs stay refused.
func TestMySQL_BinarySendLongDataAndChunkSplit(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	mkSLD := func(name string, paramID uint16, data []byte) *models.Mock {
		return roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
						Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
					},
				}},
				ReqTimestampMock: recAt,
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
	}
	liveSLD := func(paramID uint16, data []byte) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
			Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
		}}
	}

	t.Run("pdf_one_chunk_and_equal_bytes_first", func(t *testing.T) {
		pdfRecA := []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n/CreationDate(D:20261223)%%EOF")
		pdfRecB := []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n/CreationDate(D:20261224-exact)%%EOF")
		pdfLiveChanged := []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n/CreationDate(D:20261225-live)%%EOF")
		mA := mkSLD("pdf-a", 0, pdfRecA)
		mB := mkSLD("pdf-b", 0, pdfRecB)
		mm := makeExactTestMySQLManager(t, "tc-pdf-1", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		// Equal bytes wins over earlier non-equal chunk without notice.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveSLD(0, pdfRecB), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("exact PDF chunk failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 0 {
			t.Fatalf("exact PDF chunk emitted unexpected notice: %v", logs.All())
		}
		// Remaining chunk differs in binary bytes -> UNCLEAR, served with 1 notice.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveSLD(0, pdfLiveChanged), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("changed 1-chunk PDF failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 {
			t.Fatalf("changed 1-chunk PDF notices = %d, want 1", logs.Len())
		}
	})

	t.Run("pdf_three_chunks_and_rechunked_sizes", func(t *testing.T) {
		c1 := mkSLD("pdf-c1", 0, []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\nobj1-rec"))
		c2 := mkSLD("pdf-c2", 0, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x01})
		c3 := mkSLD("pdf-c3", 0, []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46})
		all := []*models.Mock{c1, c2, c3}
		mm := makeExactTestMySQLManager(t, "tc-pdf-3", all, all, all, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		// Live sends 3 chunks cut at different sizes with fresh binary bytes.
		liveChunks := [][]byte{
			[]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\nobj1-live-longer-chunk-boundary"),
			{0x89, 0x50, 0x4e, 0x47, 0x99},
			{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01},
		}
		for i, ch := range liveChunks {
			if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveSLD(0, ch), mm, &wire.DecodeContext{}); err != nil || !ok {
				t.Fatalf("3-chunk PDF chunk %d failed: ok=%v err=%v miss=%s", i, ok, err, miss)
			}
		}
		if logs.Len() != 1 {
			t.Fatalf("3-chunk PDF should emit exactly 1 notice per set, got %d", logs.Len())
		}
	})

	t.Run("utf8_chunk_split_mid_character_served_while_param_diff_refused", func(t *testing.T) {
		// "café" = [0x63 0x61 0x66 0xc3 0xa9]; chunk boundary cuts inside 'é'.
		m1 := mkSLD("utf8-split-1", 0, []byte{0x63, 0x61, 0x66, 0xc3})
		m2 := mkSLD("utf8-split-2", 0, []byte{0xa9, 0x20, 0x6f, 0x6b})
		all := []*models.Mock{m1, m2}
		mm := makeExactTestMySQLManager(t, "tc-utf8-split", all, all, all, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		// Wrong ParameterID must still be refused.
		if _, ok, _, err := replayer.MatchForTest(context.Background(), logger, liveSLD(2, []byte{0x63, 0x61, 0x66, 0xc3}), mm, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("wrong ParameterID must be refused, got ok=%v err=%v", ok, err)
		}
		// Re-cut live chunks on ParameterID 0 are served as UNCLEAR with 1 notice.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveSLD(0, []byte("café ")), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("re-cut UTF-8 chunk 1 failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveSLD(0, []byte("ok")), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("re-cut UTF-8 chunk 2 failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 {
			t.Fatalf("UTF-8 split chunks notices = %d, want 1", logs.Len())
		}
	})
}

// TestMySQL_MaskedPlusUnclearAndKnownPair verifies that recordings with
// mock.Noise (redacted secrets) + another UNCLEAR field (Prisma cuid, bcrypt
// hash) are served (literal match first, then known pair, then recorded order,
// with one notice), while a differing third column or empty live masked value
// is strictly refused.
func TestMySQL_MaskedPlusUnclearAndKnownPair(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	const insSQL = "INSERT INTO api_keys (id, api_key, user_id) VALUES (?, ?, ?)"
	strParam := func(s string) mysql.Parameter {
		return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: s}
	}
	intParam := func(n int64) mysql.Parameter {
		return mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: n}
	}

	t.Run("redacted_key_plus_cuid_and_bcrypt_served_third_col_diff_refused", func(t *testing.T) {
		mCuid := mkTestMySQLExecMock(t, "masked-cuid", insSQL,
			[]mysql.Parameter{strParam("cjld2cjxh0000qzrmn831i7rn"), strParam("sk_live_REDACTED_1111"), intParam(42)},
			"ok-cuid", recAt, []string{"^sk_live_.*$"})
		mBcrypt := mkTestMySQLExecMock(t, "masked-bcrypt", insSQL,
			[]mysql.Parameter{strParam("$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"), strParam("tok_REDACTED_2222"), intParam(99)},
			"ok-bcrypt", recAt.Add(time.Second), []string{"^tok_.*$"})
		all := []*models.Mock{mCuid, mBcrypt}
		mm := makeExactTestMySQLManager(t, "tc-masked-unclear", all, all, all, winStart, winEnd, recAt)
		dctx := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insSQL}}

		// Third column really different (user_id 777 != 42) must be REFUSED.
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestExecReq(1, []mysql.Parameter{strParam("cm9999newcuid00001111aaaa"), strParam("sk_live_LIVE_KEY_9999"), intParam(777)}), mm, dctx); err != nil || ok {
			t.Fatalf("masked + cuid with differing user_id must be REFUSED, got ok=%v err=%v", ok, err)
		}

		// Redacted key + new cuid -> SERVED.
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), logger,
			liveTestExecReq(1, []mysql.Parameter{strParam("cm9999newcuid00001111aaaa"), strParam("sk_live_LIVE_KEY_9999"), intParam(42)}), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-cuid" {
			t.Fatalf("redacted key + new cuid: want ok-cuid, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		// Redacted token + new bcrypt hash -> SERVED with unclear notice.
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), logger,
			liveTestExecReq(1, []mysql.Parameter{strParam("$2b$10$abcdefghijklmnopqrstuv1234567890ABCDEFGHIJKLMNOPQRSTU"), strParam("tok_LIVE_SECRET_8888"), intParam(99)}), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-bcrypt" {
			t.Fatalf("redacted token + new bcrypt: want ok-bcrypt, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if logs.Len() == 0 {
			t.Fatal("expected unclear notice for masked + bcrypt UNCLEAR serve")
		}
	})

	t.Run("literal_match_beats_known_pair_which_beats_recorded_order_under_unclear", func(t *testing.T) {
		const authSQL = "INSERT INTO sessions (token, hash) VALUES (?, ?)"
		// Seed binds masked placeholder tok_A -> tok_live_X.
		mSeed := mkTestMySQLQueryMock(t, "seed-pair-lit", "SELECT id FROM auth WHERE token = 'tok_A'", "seed-ok", recAt, nil, []string{"^tok_.*$"})
		mKnown := mkTestMySQLExecMock(t, "sess-known-A", authSQL,
			[]mysql.Parameter{strParam("tok_A"), strParam("$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")},
			"resp-known-A", recAt.Add(time.Second), []string{"^tok_.*$"})
		mLiteral := mkTestMySQLExecMock(t, "sess-literal-X", authSQL,
			[]mysql.Parameter{strParam("tok_live_X"), strParam("$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")},
			"resp-literal-X", recAt.Add(2*time.Second), []string{"^tok_.*$"})
		all := []*models.Mock{mSeed, mKnown, mLiteral}
		mm := makeExactTestMySQLManager(t, "tc-lit-over-known", all, all, all, winStart, winEnd, recAt)
		dctx := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: authSQL}}

		// Establish known pair tok_A <-> tok_live_X.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("SELECT id FROM auth WHERE token = 'tok_live_X'"), mm, dctx); err != nil || !ok {
			t.Fatalf("seed pair failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Live sends tok_live_X with fresh bcrypt: sess-literal-X (literal match on
		// masked token) must win over earlier sess-known-A (known pair).
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestExecReq(1, []mysql.Parameter{strParam("tok_live_X"), strParam("$2b$10$zzzzzzzzzzzzzzzzzzzzzz1234567890ABCDEFGHIJKLMNOPQRSTU")}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "resp-literal-X" {
			t.Fatalf("literal match must beat known pair: want resp-literal-X, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	t.Run("known_masked_pair_wins_over_recorded_order_under_unclear", func(t *testing.T) {
		const authSQL = "INSERT INTO sessions (token, hash) VALUES (?, ?)"
		// First call binds masked placeholder tok_B -> tok_live_B.
		mSeed := mkTestMySQLQueryMock(t, "seed-pair", "SELECT id FROM auth WHERE token = 'tok_B'", "seed-ok", recAt, nil, []string{"^tok_.*$"})
		mFirst := mkTestMySQLExecMock(t, "sess-A", authSQL,
			[]mysql.Parameter{strParam("tok_A"), strParam("$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")},
			"resp-A", recAt.Add(time.Second), []string{"^tok_.*$"})
		mSecond := mkTestMySQLExecMock(t, "sess-B", authSQL,
			[]mysql.Parameter{strParam("tok_B"), strParam("$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")},
			"resp-B", recAt.Add(2*time.Second), []string{"^tok_.*$"})
		all := []*models.Mock{mSeed, mFirst, mSecond}
		mm := makeExactTestMySQLManager(t, "tc-known-pair-unclear", all, all, all, winStart, winEnd, recAt)
		dctx := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: authSQL}}

		// Establish known pair tok_B <-> tok_live_B.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("SELECT id FROM auth WHERE token = 'tok_live_B'"), mm, dctx); err != nil || !ok {
			t.Fatalf("seed pair failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Now send tok_live_B with a fresh bcrypt hash: sess-B (known pair) must beat sess-A!
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestExecReq(1, []mysql.Parameter{strParam("tok_live_B"), strParam("$2b$10$zzzzzzzzzzzzzzzzzzzzzz1234567890ABCDEFGHIJKLMNOPQRSTU")}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "resp-B" {
			t.Fatalf("known masked pair + UNCLEAR bcrypt: want resp-B, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	t.Run("com_query_empty_live_masked_literal_refused_even_with_unclear_col", func(t *testing.T) {
		mQ := mkTestMySQLQueryMock(t, "q-masked-bcrypt",
			"INSERT INTO sessions (token, hash) VALUES ('tok_REDACTED', '$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy')",
			"ok-q", recAt, nil, []string{"^tok_.*$"})
		mm := makeExactTestMySQLManager(t, "tc-q-empty-masked", []*models.Mock{mQ}, []*models.Mock{mQ}, []*models.Mock{mQ}, winStart, winEnd, recAt)

		// Empty live masked token '' alongside fresh bcrypt hash MUST be refused.
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("INSERT INTO sessions (token, hash) VALUES ('', '$2b$10$zzzzzzzzzzzzzzzzzzzzzz1234567890ABCDEFGHIJKLMNOPQRSTU')"),
			mm, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_QUERY empty live masked literal with UNCLEAR col must be REFUSED, got ok=%v err=%v", ok, err)
		}
		// Non-empty live masked token alongside fresh bcrypt hash IS served.
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("INSERT INTO sessions (token, hash) VALUES ('tok_LIVE_999', '$2b$10$zzzzzzzzzzzzzzzzzzzzzz1234567890ABCDEFGHIJKLMNOPQRSTU')"),
			mm, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "ok-q" {
			t.Fatalf("COM_QUERY non-empty live masked literal + UNCLEAR col: want ok-q, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// Empty live masked token alongside reordered JSON object (Tier 2A) MUST also be refused.
		mJSON := mkTestMySQLQueryMock(t, "q-masked-json",
			`INSERT INTO sessions (token, meta) VALUES ('tok_REDACTED', '{"a":1,"b":2}')`,
			"ok-q-json", recAt, nil, []string{"^tok_.*$"})
		mmJSON := makeExactTestMySQLManager(t, "tc-q-empty-masked-json", []*models.Mock{mJSON}, []*models.Mock{mJSON}, []*models.Mock{mJSON}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq(`INSERT INTO sessions (token, meta) VALUES ('', '{"b":2,"a":1}')`),
			mmJSON, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_QUERY empty live masked literal with reordered JSON must be REFUSED, got ok=%v err=%v", ok, err)
		}

		// Two masked look-alikes with a new UUID (VerdictAppMinted) must emit a notice.
		mLA1 := mkTestMySQLExecMock(t, "la-1", insSQL,
			[]mysql.Parameter{strParam("550e8400-e29b-41d4-a716-446655440001"), strParam("sk_live_REDACTED_A"), intParam(7)},
			"ok-la-1", recAt, []string{"^sk_live_.*$"})
		mLA2 := mkTestMySQLExecMock(t, "la-2", insSQL,
			[]mysql.Parameter{strParam("550e8400-e29b-41d4-a716-446655440002"), strParam("sk_live_REDACTED_B"), intParam(7)},
			"ok-la-2", recAt.Add(time.Second), []string{"^sk_live_.*$"})
		allLA := []*models.Mock{mLA1, mLA2}
		mmLA := makeExactTestMySQLManager(t, "tc-masked-la-notice", allLA, allLA, allLA, winStart, winEnd, recAt)
		coreLA, logsLA := observer.New(zapcore.InfoLevel)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(coreLA),
			liveTestExecReq(1, []mysql.Parameter{strParam("6ba7b810-9dad-41d1-80b4-00c04fd43099"), strParam("sk_live_LIVE_KEY_Z"), intParam(7)}),
			mmLA, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insSQL}}); err != nil || !ok || okInfo(resp) != "ok-la-1" {
			t.Fatalf("two masked look-alikes + new UUID: want ok-la-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if logsLA.Len() == 0 {
			t.Fatal("expected look-alike notice when >=2 masked VerdictAppMinted candidates fit")
		}
	})
}

// TestMySQL_MonthlyAndYearlyTableNames verifies YYYYMM, YYYY_MM, YYYY-MM and
// plain YYYY table parts are app-made ONLY when recorded matches RecordedAt's
// month/year and live matches Now's month/year; historical static months/years
// (2020_01 vs 2020_02) stay refused.
func TestMySQL_MonthlyAndYearlyTableNames(t *testing.T) {
	nov30 := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	dec01 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	dec31 := time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)
	jan01 := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		recAt    time.Time
		liveNow  time.Time
		recSQL   string
		liveSQL  string
		wantPass bool
	}{
		{"nov30_to_dec01_YYYY_MM", nov30, dec01, "INSERT INTO events_2026_11 (id) VALUES (1)", "INSERT INTO events_2026_12 (id) VALUES (1)", true},
		{"nov30_to_dec01_YYYYMM", nov30, dec01, "INSERT INTO t_order_202611 (id) VALUES (1)", "INSERT INTO t_order_202612 (id) VALUES (1)", true},
		{"nov30_to_dec01_YYYY-MM", nov30, dec01, "INSERT INTO `events_2026-11` (id) VALUES (1)", "INSERT INTO `events_2026-12` (id) VALUES (1)", true},
		{"dec31_to_jan01_YYYY", dec31, jan01, "INSERT INTO archive_2026 (id) VALUES (1)", "INSERT INTO archive_2027 (id) VALUES (1)", true},
		{"dec31_to_jan01_YYYY_MM", dec31, jan01, "INSERT INTO events_2026_12 (id) VALUES (1)", "INSERT INTO events_2027_01 (id) VALUES (1)", true},
		{"static_2020_01_vs_2020_02_refused", nov30, dec01, "INSERT INTO events_2020_01 (id) VALUES (1)", "INSERT INTO events_2020_02 (id) VALUES (1)", false},
		{"static_archive_2020_vs_2021_refused", dec31, jan01, "INSERT INTO archive_2020 (id) VALUES (1)", "INSERT INTO archive_2021 (id) VALUES (1)", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mkTestMySQLQueryMock(t, "m-"+tc.name, tc.recSQL, "ok-"+tc.name, tc.recAt, nil, nil)
			mm := makeExactTestMySQLManager(t, "tc-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, []*models.Mock{m}, tc.recAt.Add(-time.Minute), tc.recAt.Add(time.Hour), tc.liveNow)
			_, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(tc.liveSQL), mm, &wire.DecodeContext{})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok != tc.wantPass {
				t.Fatalf("%s: got ok=%v (miss=%s), want %v", tc.name, ok, miss, tc.wantPass)
			}
		})
	}
}

// TestMySQL_PlainReadInTxAndWithSelect verifies plain READ inside a transaction
// (autocommit=0 SQLAlchemy / @Transactional) gets own last recording, then
// start-up copy (while worker recordings stay hidden); WITH ... SELECT and
// SELECT 'FOR UPDATE' are reads; SELECT ... FOR UPDATE / FOR SHARE stay writes.
func TestMySQL_PlainReadInTxAndWithSelect(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	const (
		plainSQL    = "SELECT val FROM cfg WHERE k = 'a'"
		bootOnlySQL = "SELECT val FROM cfg WHERE k = 'boot_only'"
		withSQL     = "WITH c AS (SELECT k, val FROM cfg) SELECT val FROM c WHERE k = 'a'"
		litLockSQL  = "SELECT 'FOR UPDATE' AS label FROM cfg WHERE k = 'a'"
		forShareSQL = "SELECT val FROM cfg WHERE k = 'a' FOR SHARE"
	)

	bootPlain := mkTestMySQLQueryMock(t, "boot-plain", plainSQL, "boot-val", recAt.Add(-2*time.Minute), nil, nil)
	bootOnly := mkTestMySQLQueryMock(t, "boot-only", bootOnlySQL, "boot-only-val", recAt.Add(-2*time.Minute), nil, nil)
	workerWriteSQL := "UPDATE cfg SET val = 'x' WHERE k = 'w'"
	workerWrite := mkTestMySQLQueryMock(t, "worker-write", workerWriteSQL, "worker-write-val", recAt.Add(-time.Minute), nil, nil)
	ownWrite := mkTestMySQLQueryMock(t, "own-write", workerWriteSQL, "own-write-val", recAt.Add(4*time.Second), nil, nil)

	ownPlain := mkTestMySQLQueryMock(t, "own-plain", plainSQL, "own-val", recAt, nil, nil)
	ownWith := mkTestMySQLQueryMock(t, "own-with", withSQL, "with-val", recAt.Add(time.Second), nil, nil)
	ownLit := mkTestMySQLQueryMock(t, "own-lit", litLockSQL, "lit-val", recAt.Add(2*time.Second), nil, nil)
	ownShare := mkTestMySQLQueryMock(t, "own-share", forShareSQL, "share-val", recAt.Add(3*time.Second), nil, nil)

	all := []*models.Mock{bootPlain, bootOnly, workerWrite, ownPlain, ownWith, ownLit, ownShare, ownWrite}
	own := []*models.Mock{ownPlain, ownWith, ownLit, ownShare, ownWrite}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, all, models.BaseTime, winEnd)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-intx-read", Start: winStart, End: winEnd},
	})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bootPlain.Name, bootOnly.Name}, []string{workerWrite.Name})
	mm.ServeExactWorker([]string{workerWrite.Name})
	mm.ServeExactTest("tc-intx-read", own)
	dctxTx := &wire.DecodeContext{InTx: true, AutocommitOff: true}

	// 1. Plain SELECT in tx: 1st call consumes ownPlain, 2nd call repeats ownPlain (own last recording before boot).
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(plainSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "own-val" {
		t.Fatalf("1st in-tx plain SELECT: got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(plainSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "own-val" {
		t.Fatalf("2nd in-tx plain SELECT: want own-val, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}

	// 2. Plain SELECT in tx with NO own recording falls back to start-up pool copy.
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(bootOnlySQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "boot-only-val" {
		t.Fatalf("in-tx plain SELECT start-up copy fallback: want boot-only-val, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}
	// 3. Repeated WRITE in tx stays refused even when a worker copy exists (worker stays hidden).
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(workerWriteSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "own-write-val" {
		t.Fatalf("1st in-tx WRITE: got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(workerWriteSQL), mm, dctxTx); err != nil || ok {
		t.Fatalf("2nd in-tx WRITE must be refused (worker copy hidden), got ok=%v err=%v", ok, err)
	}

	// 4. WITH ... SELECT in tx is treated as a read and repeats ownWith.
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(withSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "with-val" {
		t.Fatalf("1st WITH SELECT: got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(withSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "with-val" {
		t.Fatalf("2nd WITH SELECT: want with-val, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}

	// 5. SELECT 'FOR UPDATE' (string literal) is a read and repeats.
	if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(litLockSQL), mm, dctxTx); err != nil || !ok {
		t.Fatalf("1st SELECT 'FOR UPDATE': got ok=%v err=%v miss=%s", ok, err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(litLockSQL), mm, dctxTx); err != nil || !ok || okInfo(resp) != "lit-val" {
		t.Fatalf("2nd SELECT 'FOR UPDATE': want lit-val, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}

	// 6. Real SELECT ... FOR SHARE stays a write: 2nd call refused.
	if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(forShareSQL), mm, dctxTx); err != nil || !ok {
		t.Fatalf("1st FOR SHARE: got ok=%v err=%v miss=%s", ok, err, miss)
	}
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(forShareSQL), mm, dctxTx); err != nil || ok {
		t.Fatalf("2nd FOR SHARE must be refused, got ok=%v err=%v", ok, err)
	}
}

// multiProcScopedView mimics scopedMockDb in multi-process keploy mock replay:
// Keep/WhenRestaged/ColdCacheReadPool forward to the shared MockManager while
// GetFilteredMocks/GetUnFilteredMocks return this process's own mocks and
// OutsidePoolRevision returns rev=0 (KeptGeneration == false).
type multiProcScopedView struct {
	*proxy.MockManager
	viewID     uint64
	filtered   []*models.Mock
	unfiltered []*models.Mock
}

func (v *multiProcScopedView) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return v.filtered, nil
}

func (v *multiProcScopedView) GetSessionMocks() ([]*models.Mock, error) {
	return v.unfiltered, nil
}

func (v *multiProcScopedView) GetSessionScopedMocks() ([]*models.Mock, error) {
	return v.unfiltered, nil
}

func (v *multiProcScopedView) OutsidePoolRevision(models.Kind) (uint64, bool) {
	return 0, true
}

func (v *multiProcScopedView) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return v.viewID, v.filtered, true
}

func (v *multiProcScopedView) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, restaged := v.MockManager.HoldToRound(call)
	return v, restaged
}

// TestMySQL_RealColdCacheStoreTwoUsersTwoDBs verifies cold-cache reads against
// the real MockManager + DiskMocks cold-cache store: user comes from
// HandshakeResponse41.Username via connID (never Metadata["user"]), two users
// and two databases stay isolated, COM_CHANGE_USER fails closed even when
// liveUser is empty, multi-process shared-Keep views stay isolated in both
// orders, writes are never served, and plain in-tx reads ARE served.
func TestMySQL_RealColdCacheStoreTwoUsersTwoDBs(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	const (
		readSQL  = "SELECT rate FROM fx_rates WHERE pair = 'USDINR'"
		writeSQL = "UPDATE fx_rates SET rate = 85 WHERE pair = 'USDINR'"
	)

	mkHandshake := func(name, connID, user, db string, at time.Time) *models.Mock {
		return roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config", "connID": connID, "database": db},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
						Message: &mysql.HandshakeResponse41Packet{Username: user, Database: db},
					},
				}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{}}}},
				ReqTimestampMock: at,
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		})
	}

	hsAliceA := mkHandshake("hs-alice-dba", "conn-alice-a", "alice", "db_a", base.Add(time.Second))
	hsBobA := mkHandshake("hs-bob-dba", "conn-bob-a", "bob", "db_a", base.Add(2*time.Second))
	hsAliceB := mkHandshake("hs-alice-dbb", "conn-alice-b", "alice", "db_b", base.Add(3*time.Second))

	// Recorded in test-1 on conn-alice-a (NO Metadata["user"], matching real recorder).
	mReadAliceA := mkTestMySQLQueryMock(t, "t1-read-alice-dba", readSQL, "rate-alice-dba", base.Add(12*time.Second),
		map[string]string{"connID": "conn-alice-a", "database": "db_a", "inTx": "true"}, nil)
	mWriteAliceA := mkTestMySQLQueryMock(t, "t1-write-alice-dba", writeSQL, "write-alice-dba", base.Add(13*time.Second),
		map[string]string{"connID": "conn-alice-a", "database": "db_a"}, nil)
	mT2Other := mkTestMySQLQueryMock(t, "t2-other", "SELECT 1", "one", base.Add(22*time.Second),
		map[string]string{"connID": "conn-alice-a", "database": "db_a"}, nil)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range []*models.Mock{mReadAliceA, mWriteAliceA, mT2Other} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(18 * time.Second)},
		{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(28 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{mT2Other}, []*models.Mock{hsAliceA, hsBobA, hsAliceB}, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{
		mReadAliceA.Name:  "test-1",
		mWriteAliceA.Name: "test-1",
		mT2Other.Name:     "test-2",
	}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-2", []*models.Mock{mT2Other})
	restoreProof := replayer.SetMySQLUserViewProofForTest(func(_ integrations.MockMemDb, _, u1, u2 string) bool {
		return (u1 == "alice" && u2 == "bob") || (u1 == "bob" && u2 == "alice")
	})
	defer restoreProof()
	// Seed alice as a seen live login so alice/bob are proven two active users.
	_, _, _, _ = replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("SELECT 1"), mm, &wire.DecodeContext{Database: "db_a", Username: "alice"})

	// 1. Different user (bob on db_a) must NOT get alice's cold-cache read.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "bob"}); err != nil || ok {
		t.Fatalf("cold cache leaked alice's read to bob: ok=%v err=%v", ok, err)
	}
	// 2. Live COM_CHANGE_USER (UsernameUnknown=true) must fail closed.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "alice", UsernameUnknown: true}); err != nil || ok {
		t.Fatalf("cold cache must fail closed on UsernameUnknown=true: ok=%v err=%v", ok, err)
	}
	// 3. Different database (alice on db_b) must NOT get db_a's cold-cache read.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_b", Username: "alice"}); err != nil || ok {
		t.Fatalf("cold cache leaked db_a read to db_b: ok=%v err=%v", ok, err)
	}
	// 4. A WRITE (UPDATE) by alice on db_a must NEVER be served from cold cache.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(writeSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "alice"}); err != nil || ok {
		t.Fatalf("cold cache must never serve a WRITE: ok=%v err=%v", ok, err)
	}
	// 5. Same user (alice) + same DB (db_a) inside a transaction (InTx=true) -> SERVED from real cold-cache store!
	resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "alice", InTx: true})
	if err != nil || !ok || okInfo(resp) != "rate-alice-dba" {
		t.Fatalf("real cold-cache read for alice on db_a (InTx=true): want rate-alice-dba, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
	}
	served, notices := mm.ColdCacheStats()
	if len(served) != 1 || served[0] != mReadAliceA.Name || len(notices) == 0 {
		t.Fatalf("real MockManager ColdCacheStats = (served=%v, notices=%+v), want [%s] + notice", served, notices, mReadAliceA.Name)
	}
	// Verify ColdCacheReadPool itself was genuinely active on merged head.
	if _, active := integrations.ColdCacheReadPool(mm, models.MySQL, []string{"Q:" + readSQL}); !active {
		t.Fatal("expected real ColdCacheReadPool to be active on merged MockManager")
	}

	t.Run("recorded_com_change_user_fails_closed_even_when_live_user_empty", func(t *testing.T) {
		mChange := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "chg-user-c1",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config", "connID": "conn-chg", "database": "db_a"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_CHANGE_USER"},
						Message: &mysql.ChangeUserPacket{},
					},
				}},
				ReqTimestampMock: base.Add(3 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		mReadChg := mkTestMySQLQueryMock(t, "t1-read-chg", readSQL, "rate-chg", base.Add(12*time.Second),
			map[string]string{"connID": "conn-chg", "database": "db_a"}, nil)
		diskChg, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = diskChg.Close() })
		_ = diskChg.Add(mReadChg)
		_ = diskChg.Add(mT2Other)
		diskChg.Finalize()
		mmChg := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmChg.Close)
		mmChg.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(18 * time.Second)},
			{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(28 * time.Second)},
		})
		mmChg.SetMocksWithWindow([]*models.Mock{mT2Other}, []*models.Mock{mkHandshake("hs-chg", "conn-chg", "alice", "db_a", base.Add(time.Second)), mChange}, models.BaseTime, base.Add(time.Hour))
		mmChg.SetColdCacheSource(diskChg.RangeKeysMeta)
		mmChg.SetColdCacheOwners(map[string]string{mReadChg.Name: "test-1", mT2Other.Name: "test-2"}, []string{"test-1", "test-2"}, nil, false)
		mmChg.ServeExactTest("test-2", []*models.Mock{mT2Other})

		// Even with liveUser == "", recorded COM_CHANGE_USER on conn-chg must fail closed.
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mmChg, &wire.DecodeContext{Database: "db_a", Username: ""}); err != nil || ok {
			t.Fatalf("recorded COM_CHANGE_USER must fail closed even when liveUser is empty: ok=%v err=%v", ok, err)
		}
	})

	t.Run("two_process_shared_keep_conn_user_isolation_both_orders", func(t *testing.T) {
		for _, p2First := range []bool{false, true} {
			mReadShared := mkTestMySQLQueryMock(t, "t1-read-c1", readSQL, "rate-c1", base.Add(12*time.Second),
				map[string]string{"connID": "1", "database": "db_a"}, nil)
			diskMP, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = diskMP.Close() })
			_ = diskMP.Add(mReadShared)
			_ = diskMP.Add(mT2Other)
			diskMP.Finalize()

			sharedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(sharedMM.Close)
			sharedMM.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(18 * time.Second)},
				{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(28 * time.Second)},
			})
			sharedMM.SetMocksWithWindow([]*models.Mock{mT2Other}, nil, models.BaseTime, base.Add(time.Hour))
			sharedMM.SetColdCacheSource(diskMP.RangeKeysMeta)
			sharedMM.SetColdCacheOwners(map[string]string{mReadShared.Name: "test-1", mT2Other.Name: "test-2"}, []string{"test-1", "test-2"}, nil, false)
			sharedMM.ServeExactTest("test-2", []*models.Mock{mT2Other})
			// Seed both alice and bob as live-seen logins on sharedMM so per-process
			// connID->user isolation is enforced under DBUserViewProof.
			_, _, _, _ = replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("SELECT 1"), sharedMM, &wire.DecodeContext{Database: "db_a", Username: "alice"})
			_, _, _, _ = replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("SELECT 1"), sharedMM, &wire.DecodeContext{Database: "db_a", Username: "bob"})

			// Process 1 has connID "1" -> alice; Process 2 has connID "1" -> bob.
			p1 := &multiProcScopedView{
				MockManager: sharedMM,
				viewID:      101,
				filtered:    []*models.Mock{mT2Other},
				unfiltered:  []*models.Mock{mkHandshake("p1-hs", "1", "alice", "db_a", base.Add(time.Second))},
			}
			p2 := &multiProcScopedView{
				MockManager: sharedMM,
				viewID:      202,
				filtered:    []*models.Mock{mT2Other},
				unfiltered:  []*models.Mock{mkHandshake("p2-hs", "1", "bob", "db_a", base.Add(time.Second))},
			}
			checkP1 := func() {
				_, _, _, _ = replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("SELECT 1"), p1, &wire.DecodeContext{Database: "db_a", Username: "alice"})
				if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), p1, &wire.DecodeContext{Database: "db_a", Username: "bob"}); err != nil || ok {
					t.Fatalf("p2First=%v: p1 (connID=1 alice) leaked to bob", p2First)
				}
				if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), p1, &wire.DecodeContext{Database: "db_a", Username: "alice"}); err != nil || !ok || okInfo(resp) != "rate-c1" {
					t.Fatalf("p2First=%v: p1 (connID=1 alice) failed: ok=%v info=%q err=%v miss=%s", p2First, ok, okInfo(resp), err, miss)
				}
			}
			checkP2 := func() {
				_, _, _, _ = replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("SELECT 1"), p2, &wire.DecodeContext{Database: "db_a", Username: "bob"})
				if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), p2, &wire.DecodeContext{Database: "db_a", Username: "alice"}); err != nil || ok {
					t.Fatalf("p2First=%v: p2 (connID=1 bob) leaked to alice", p2First)
				}
				if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), p2, &wire.DecodeContext{Database: "db_a", Username: "bob"}); err != nil || !ok || okInfo(resp) != "rate-c1" {
					t.Fatalf("p2First=%v: p2 (connID=1 bob) failed: ok=%v info=%q err=%v miss=%s", p2First, ok, okInfo(resp), err, miss)
				}
			}
			if p2First {
				checkP2()
				checkP1()
			} else {
				checkP1()
				checkP2()
			}
		}
	})
}

// TestMySQL_LoadDataInitDBLargeUnorderedAndNoticeCap verifies:
//   - LOAD DATA raw-text comparison + schema-diff notice;
//   - COM_INIT_DB dynamic schema names + exact match suppressing premature notice;
//   - 5,000-element reordered JSON array & SQL IN list + >=8 hex / 5+ digit temp
//     table names (including COM_STMT_PREPARE session-pair memory);
//   - "and more" final notice after 64 distinct notice shapes.
func TestMySQL_LoadDataInitDBLargeUnorderedAndNoticeCap(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	t.Run("load_data_raw_text_and_schema_diff_notice", func(t *testing.T) {
		mLoad := mkTestMySQLQueryMock(t, "load-a", "LOAD DATA INFILE 'a.csv' INTO TABLE items", "load-ok", recAt, map[string]string{"database": "tenant_a"}, nil)
		mm := makeExactTestMySQLManager(t, "tc-load", []*models.Mock{mLoad}, []*models.Mock{mLoad}, []*models.Mock{mLoad}, winStart, winEnd, recAt)
		// Different table name -> structural mismatch -> REFUSED.
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("LOAD DATA INFILE 'a.csv' INTO TABLE users"), mm, &wire.DecodeContext{Database: "tenant_a"}); err != nil || ok {
			t.Fatalf("LOAD DATA different table must be REFUSED, got ok=%v err=%v", ok, err)
		}
		// File name goes to value judge (dynamicval): a.csv vs b.csv is UNCLEAR
		// -> served with 1 notice (never refused by a parser-local rule).
		coreFile, logsFile := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(coreFile), liveTestQueryReq("LOAD DATA INFILE 'b.csv' INTO TABLE items"), mm, &wire.DecodeContext{Database: "tenant_a"}); err != nil || !ok {
			t.Fatalf("LOAD DATA a.csv vs b.csv: want SERVED with 1 notice via value judge, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logsFile.Len() != 1 {
			t.Fatalf("LOAD DATA a.csv vs b.csv notices = %d, want 1", logsFile.Len())
		}

		// Schema-diff notice on exact LOAD DATA text must NOT log schema values.
		mLoadS := mkTestMySQLQueryMock(t, "load-s", "LOAD DATA INFILE 'a.csv' INTO TABLE items", "load-s-ok", recAt, map[string]string{"database": "tenant_a"}, nil)
		mmS := makeExactTestMySQLManager(t, "tc-load-s", []*models.Mock{mLoadS}, []*models.Mock{mLoadS}, []*models.Mock{mLoadS}, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("LOAD DATA INFILE 'a.csv' INTO TABLE items"), mmS, &wire.DecodeContext{Database: "tenant_b"}); err != nil || !ok {
			t.Fatalf("LOAD DATA exact text with differing schema: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, "schema") {
			t.Fatalf("expected 1 schema-diff notice, got %v", logs.All())
		}
		if ctxMap := logs.All()[0].ContextMap(); ctxMap["recordedSchema"] != nil || ctxMap["liveSchema"] != nil {
			t.Fatalf("schema-diff notice must not log schema values, got %v", ctxMap)
		}

		// LOAD DATA INFILE & LOAD DATA FROM S3 with app-made UUID file name -> SERVED;
		// different table -> REFUSED.
		mLoadUUID := mkTestMySQLQueryMock(t, "load-uuid",
			"LOAD DATA INFILE '/tmp/import_550e8400-e29b-41d4-a716-446655440001.csv' INTO TABLE items",
			"load-uuid-ok", recAt, nil, nil)
		mmUUID := makeExactTestMySQLManager(t, "tc-load-uuid", []*models.Mock{mLoadUUID}, []*models.Mock{mLoadUUID}, []*models.Mock{mLoadUUID}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("LOAD DATA INFILE '/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv' INTO TABLE users"),
			mmUUID, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("LOAD DATA different table must be REFUSED, got ok=%v err=%v", ok, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("LOAD DATA INFILE '/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv' INTO TABLE items"),
			mmUUID, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "load-uuid-ok" {
			t.Fatalf("LOAD DATA with new UUID filename: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mS3 := mkTestMySQLQueryMock(t, "load-s3",
			"LOAD DATA FROM S3 's3://bucket/import_550e8400-e29b-41d4-a716-446655440001.csv' INTO TABLE items",
			"load-s3-ok", recAt, nil, nil)
		mmS3 := makeExactTestMySQLManager(t, "tc-load-s3", []*models.Mock{mS3}, []*models.Mock{mS3}, []*models.Mock{mS3}, winStart, winEnd, recAt)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("LOAD DATA FROM S3 's3://bucket/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv' INTO TABLE items"),
			mmS3, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "load-s3-ok" {
			t.Fatalf("LOAD DATA FROM S3 with new UUID filename: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// LOAD DATA FROM S3 with date folders (YYYY/MM/DD, YYYY/MM/DD/HH, dt=YYYY-MM-DD,
		// and date folder + UUID filename) all go through the value judge -> SERVED.
		nov30 := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
		dec01 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name     string
			recPath  string
			livePath string
		}{
			{"date_folder_fixed", "s3://bucket/exports/2026/11/30/orders.csv", "s3://bucket/exports/2026/12/01/orders.csv"},
			{"date_folder_uuid", "s3://bucket/exports/2026/11/30/import_550e8400-e29b-41d4-a716-446655440001.csv", "s3://bucket/exports/2026/12/01/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv"},
			{"date_folder_hour", "s3://bucket/exports/2026/11/30/23/orders.csv", "s3://bucket/exports/2026/12/01/01/orders.csv"},
			{"hive_dt", "s3://bucket/exports/dt=2026-11-30/orders.csv", "s3://bucket/exports/dt=2026-12-01/orders.csv"},
		} {
			mDate := mkTestMySQLQueryMock(t, "load-date-"+tc.name,
				"LOAD DATA FROM S3 '"+tc.recPath+"' INTO TABLE items",
				"load-date-ok-"+tc.name, nov30, nil, nil)
			mmDate := makeExactTestMySQLManager(t, "tc-load-date-"+tc.name, []*models.Mock{mDate}, []*models.Mock{mDate}, []*models.Mock{mDate}, nov30.Add(-time.Minute), nov30.Add(time.Hour), dec01)
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
				liveTestQueryReq("LOAD DATA FROM S3 '"+tc.livePath+"' INTO TABLE items"),
				mmDate, &wire.DecodeContext{})
			if err != nil || !ok {
				t.Fatalf("LOAD DATA S3 %s: got ok=%v info=%q err=%v miss=%s, want SERVED", tc.name, ok, okInfo(resp), err, miss)
			}
		}

		// Traced XA statement with changing traceparent comment -> SERVED;
		// plain numeric decimal literal in raw SQL (VALUES ROW) -> REFUSED;
		// line comment with apostrophe before different verb -> REFUSED.
		mTracedXA := mkTestMySQLQueryMock(t, "xa-traced",
			"/*traceparent='00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1111111111111111-01'*/ XA START 0x6162636465663031, 0x7172737475763032, 1",
			"xa-traced-ok", recAt, nil, nil)
		mmTracedXA := makeExactTestMySQLManager(t, "tc-xa-traced", []*models.Mock{mTracedXA}, []*models.Mock{mTracedXA}, []*models.Mock{mTracedXA}, winStart, winEnd, recAt)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("/*traceparent='00-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-2222222222222222-01'*/ XA START 0x3938373635343332, 0x4142434445463930, 1"),
			mmTracedXA, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "xa-traced-ok" {
			t.Fatalf("traced XA START with new traceparent & hex xid: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mRawDec := mkTestMySQLQueryMock(t, "raw-dec", "VALUES ROW(10000.00)", "raw-dec-ok", recAt, nil, nil)
		mmRawDec := makeExactTestMySQLManager(t, "tc-raw-dec", []*models.Mock{mRawDec}, []*models.Mock{mRawDec}, []*models.Mock{mRawDec}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("VALUES ROW(20000.00)"), mmRawDec, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("raw SQL decimal literal 10000.00 vs 20000.00 must be REFUSED, got ok=%v err=%v", ok, err)
		}
		mLineCmt := mkTestMySQLQueryMock(t, "raw-line-cmt", "-- don't\nXA START 0x6162636465663031", "raw-cmt-ok", recAt, nil, nil)
		mmLineCmt := makeExactTestMySQLManager(t, "tc-raw-cmt", []*models.Mock{mLineCmt}, []*models.Mock{mLineCmt}, []*models.Mock{mLineCmt}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("-- don't\nXA ROLLBACK 0x3938373635343332"), mmLineCmt, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("line comment with apostrophe before XA ROLLBACK must be REFUSED, got ok=%v err=%v", ok, err)
		}

		// XA START / END / PREPARE / COMMIT with new hex xids -> SERVED (with at most notice),
		// different XA verb -> REFUSED.
		xaRecs := []*models.Mock{
			mkTestMySQLQueryMock(t, "xa-start", "XA START 0x6162636465663031, 0x7172737475763032, 1", "xa-start-ok", recAt, nil, nil),
			mkTestMySQLQueryMock(t, "xa-end", "XA END 0x6162636465663031, 0x7172737475763032, 1", "xa-end-ok", recAt, nil, nil),
			mkTestMySQLQueryMock(t, "xa-prep", "XA PREPARE 0x6162636465663031, 0x7172737475763032, 1", "xa-prep-ok", recAt, nil, nil),
			mkTestMySQLQueryMock(t, "xa-commit", "XA COMMIT 0x6162636465663031, 0x7172737475763032, 1", "xa-commit-ok", recAt, nil, nil),
		}
		mmXA := makeExactTestMySQLManager(t, "tc-xa", xaRecs, xaRecs, xaRecs, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq("XA ROLLBACK 0x3938373635343332, 0x4142434445463930, 1"),
			mmXA, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("XA ROLLBACK when only START/END/PREPARE/COMMIT recorded must be REFUSED, got ok=%v err=%v", ok, err)
		}
		for _, tc := range []struct {
			sql  string
			want string
		}{
			{"XA START 0x3938373635343332, 0x4142434445463930, 1", "xa-start-ok"},
			{"XA END 0x3938373635343332, 0x4142434445463930, 1", "xa-end-ok"},
			{"XA PREPARE 0x3938373635343332, 0x4142434445463930, 1", "xa-prep-ok"},
			{"XA COMMIT 0x3938373635343332, 0x4142434445463930, 1", "xa-commit-ok"},
		} {
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(tc.sql), mmXA, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != tc.want {
				t.Fatalf("%s: want SERVED %q, got ok=%v info=%q err=%v miss=%s", tc.sql, tc.want, ok, okInfo(resp), err, miss)
			}
		}
	})

	t.Run("com_init_db_dynamic_schema_and_exact_suppresses_unclear_notice", func(t *testing.T) {
		mkInit := func(name, schema string) *models.Mock {
			return roundTripMySQLMockYAML(t, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(schema) + 1)}, Type: "COM_INIT_DB"},
							Message: &mysql.InitDBPacket{Command: 0x02, Schema: schema},
						},
					}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"}, Message: &mysql.OKPacket{Info: "db-" + schema}}}},
					ReqTimestampMock: recAt,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
		}
		liveInit := func(schema string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(schema) + 1)}, Type: "COM_INIT_DB"},
				Message: &mysql.InitDBPacket{Command: 0x02, Schema: schema},
			}}
		}
		mUUID := mkInit("init-uuid", "tenant_550e8400-e29b-41d4-a716-446655440001")
		mm := makeExactTestMySQLManager(t, "tc-init-dyn", []*models.Mock{mUUID}, []*models.Mock{mUUID}, []*models.Mock{mUUID}, winStart, winEnd, recAt)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveInit("tenant_6ba7b810-9dad-41d1-80b4-00c04fd43002"), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("COM_INIT_DB tenant_<uuid>: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Non-exact UNCLEAR candidate listed before exact schema candidate:
		// exact match must win with ZERO unclear notices.
		mUnclearFirst := mkInit("init-unclear-first", "tmp_db_10001")
		mExactSecond := mkInit("init-exact-second", "tmp_db_98213")
		allInit := []*models.Mock{mUnclearFirst, mExactSecond}
		mmExact := makeExactTestMySQLManager(t, "tc-init-exact-no-notice", allInit, allInit, allInit, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(core), liveInit("tmp_db_98213"), mmExact, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "db-tmp_db_98213" {
			t.Fatalf("COM_INIT_DB exact match failed: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if logs.Len() != 0 {
			t.Fatalf("COM_INIT_DB exact match emitted premature notice: %v", logs.All())
		}
	})

	t.Run("5000_reordered_json_array_in_list_hex_and_temp_tables", func(t *testing.T) {
		const n = 5000
		var recArr, liveArr, recIn, liveIn strings.Builder
		recArr.WriteByte('[')
		liveArr.WriteByte('[')
		for i := 0; i < n; i++ {
			if i > 0 {
				recArr.WriteByte(',')
				liveArr.WriteByte(',')
				recIn.WriteByte(',')
				liveIn.WriteByte(',')
			}
			fmt.Fprintf(&recArr, "%d", i+1)
			fmt.Fprintf(&liveArr, "%d", n-i)
			fmt.Fprintf(&recIn, "%d", i+1)
			fmt.Fprintf(&liveIn, "%d", n-i)
		}
		recArr.WriteByte(']')
		liveArr.WriteByte(']')

		const jsonSQL = "INSERT INTO docs (payload) VALUES (?)"
		mJSON := mkTestMySQLExecMock(t, "json-5000", jsonSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recArr.String()}}, "ok-json-5000", recAt, nil)
		mmJSON := makeExactTestMySQLManager(t, "tc-json-5000", []*models.Mock{mJSON}, []*models.Mock{mJSON}, []*models.Mock{mJSON}, winStart, winEnd, recAt)
		dctxJSON := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: jsonSQL}}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveArr.String()}}), mmJSON, dctxJSON); err != nil || !ok || okInfo(resp) != "ok-json-5000" {
			t.Fatalf("5000-item reordered JSON array: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// SQL IN list with 5,000 reordered IDs -> SERVED.
		recInSQL := "SELECT id FROM items WHERE id IN (" + recIn.String() + ")"
		liveInSQL := "SELECT id FROM items WHERE id IN (" + liveIn.String() + ")"
		mIn := mkTestMySQLQueryMock(t, "in-5000", recInSQL, "ok-in-5000", recAt, nil, nil)
		mmIn := makeExactTestMySQLManager(t, "tc-in-5000", []*models.Mock{mIn}, []*models.Mock{mIn}, []*models.Mock{mIn}, winStart, winEnd, recAt)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(liveInSQL), mmIn, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "ok-in-5000" {
			t.Fatalf("5000-item reordered SQL IN list: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// Reordered JSON array containing [uuid, "pending", time] vs
		// [new uuid, "shipped", time]: per strict rule, word-vs-id pairing
		// is ranked last rather than refused by an unlisted rule; dynamicval
		// calls "pending" vs a UUID Unclear, so it is served with 1 notice.
		// (Point-6 test change disclosed in READY.)
		mWordList := mkTestMySQLQueryMock(t, "json-word-id-list",
			`INSERT INTO jobs (meta) VALUES ('["550e8400-e29b-41d4-a716-446655440001","pending","2026-11-30T23:00:00Z"]')`,
			"ok-word-list", recAt, nil, nil)
		mmWordList := makeExactTestMySQLManager(t, "tc-word-list", []*models.Mock{mWordList}, []*models.Mock{mWordList}, []*models.Mock{mWordList}, winStart, winEnd, recAt)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq(`INSERT INTO jobs (meta) VALUES ('["6ba7b810-9dad-41d1-80b4-00c04fd43002","shipped","2026-11-30T23:00:05Z"]')`),
			mmWordList, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("JSON list [uuid,pending,time] vs [new uuid,shipped,time]: want SERVED per Decision rule, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Decision rule: one unequal item left on each side after stripping
		// equal items is judged like a single value by dynamicval (served with 1 notice).
		mOneLeft := mkTestMySQLQueryMock(t, "json-one-left",
			`INSERT INTO jobs (meta) VALUES ('["ok","label"]')`, "ok-one-left", recAt, nil, nil)
		mmOneLeft := makeExactTestMySQLManager(t, "tc-one-left", []*models.Mock{mOneLeft}, []*models.Mock{mOneLeft}, []*models.Mock{mOneLeft}, winStart, winEnd, recAt)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestQueryReq(`INSERT INTO jobs (meta) VALUES ('["ok","6ba7b810-9dad-41d1-80b4-00c04fd43002"]')`),
			mmOneLeft, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("JSON list with 1 unequal item left (word vs uuid): want SERVED via dynamicval, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Depth limit inside a bipartite JSON array returns Unclear (served with 1 notice).
		// pair check returns Unclear (served in recorded order with 1 notice).
		nest := func(leaf string) string {
			var sb strings.Builder
			for i := 0; i < 70; i++ {
				sb.WriteString(`{"n":`)
			}
			sb.WriteString(`"` + leaf + `"`)
			for i := 0; i < 70; i++ {
				sb.WriteByte('}')
			}
			return sb.String()
		}
		recDeep := `[{"u":"aB3xY9z","deep":` + nest("rec") + `},{"k":"same"}]`
		liveDeep := `[{"k":"same"},{"u":"kM8pQ2w","deep":` + nest("live") + `}]`
		mDeep := mkTestMySQLQueryMock(t, "json-deep-bipartite", "INSERT INTO jobs (meta) VALUES ('"+recDeep+"')", "ok-deep", recAt, nil, nil)
		mmDeep := makeExactTestMySQLManager(t, "tc-deep", []*models.Mock{mDeep}, []*models.Mock{mDeep}, []*models.Mock{mDeep}, winStart, winEnd, recAt)
		deepCore, deepLogs := observer.New(zapcore.InfoLevel)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(deepCore),
			liveTestQueryReq("INSERT INTO jobs (meta) VALUES ('"+liveDeep+"')"),
			mmDeep, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "ok-deep" || deepLogs.Len() != 1 {
			t.Fatalf("JSON bipartite pair hitting depth limit: want SERVED with 1 notice, got resp=%q ok=%v err=%v miss=%s logs=%d", okInfo(resp), ok, err, miss, deepLogs.Len())
		}

		// >=8 hex table suffix with letters+digits (and same-length 8+ all-digit
		// non-calendar draw, 1-in-22 random hex case) -> SERVED with 1 notice;
		// two pure-letter names (deadbeef vs cafebabe), static calendar (20200101),
		// short digits (1234) -> REFUSED.
		mPureAlpha := mkTestMySQLQueryMock(t, "tbl-hex-pure-alpha", "INSERT INTO tmp_deadbeef (id) VALUES (1)", "ok-hex-alpha", recAt, nil, nil)
		mmPureAlpha := makeExactTestMySQLManager(t, "tc-tbl-hex-alpha", []*models.Mock{mPureAlpha}, []*models.Mock{mPureAlpha}, []*models.Mock{mPureAlpha}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("INSERT INTO tmp_cafebabe (id) VALUES (1)"), mmPureAlpha, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("pure-letter hex table parts (tmp_deadbeef vs tmp_cafebabe) must be REFUSED, got ok=%v err=%v", ok, err)
		}
		mHex := mkTestMySQLQueryMock(t, "tbl-hex", "INSERT INTO tmp_a1b2c3d4 (id) VALUES (1)", "ok-hex", recAt, nil, nil)
		mmHex := makeExactTestMySQLManager(t, "tc-tbl-hex", []*models.Mock{mHex}, []*models.Mock{mHex}, []*models.Mock{mHex}, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_20200101 (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("static calendar table part against hex must be REFUSED, got ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_1234 (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("short pure-digit table part against hex must be REFUSED, got ok=%v err=%v", ok, err)
		}
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_e5f60789 (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("8+ hex table part with letters+digits: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 {
			t.Fatalf("8+ hex table part notices = %d, want 1", logs.Len())
		}
		mHexDig := mkTestMySQLQueryMock(t, "tbl-hex-dig", "INSERT INTO tmp_a1b2c3d4 (id) VALUES (1)", "ok-hex-dig", recAt, nil, nil)
		mmHexDig := makeExactTestMySQLManager(t, "tc-tbl-hex-dig", []*models.Mock{mHexDig}, []*models.Mock{mHexDig}, []*models.Mock{mHexDig}, winStart, winEnd, recAt)
		coreDig, logsDig := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(coreDig), liveTestQueryReq("INSERT INTO tmp_49281736 (id) VALUES (1)"), mmHexDig, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("same-length 8-hex all-digit draw: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logsDig.Len() != 1 {
			t.Fatalf("same-length 8-hex all-digit notices = %d, want 1", logsDig.Len())
		}

		// 5+ digit plain-number temp tables -> UNCLEAR with 1 notice, <5 digits
		// refused, and session-known pair wins (for both COM_QUERY and COM_STMT_PREPARE).
		mShort := mkTestMySQLQueryMock(t, "tbl-short-num", "INSERT INTO shard_1234 (id) VALUES (1)", "ok-short", recAt, nil, nil)
		mmShort := makeExactTestMySQLManager(t, "tc-short-num", []*models.Mock{mShort}, []*models.Mock{mShort}, []*models.Mock{mShort}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("INSERT INTO shard_5678 (id) VALUES (1)"), mmShort, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("4-digit table diff shard_1234 vs shard_5678 must be REFUSED, got ok=%v err=%v", ok, err)
		}
		mTempSeed := mkTestMySQLQueryMock(t, "tmp-seed", "CREATE TEMPORARY TABLE tmp_work_20002 (id INT)", "seed-ok", recAt, nil, nil)
		mTempA := mkTestMySQLQueryMock(t, "tmp-a", "INSERT INTO tmp_work_10001 (id) VALUES (1)", "ans-10001", recAt.Add(time.Second), nil, nil)
		mTempB := mkTestMySQLQueryMock(t, "tmp-b", "INSERT INTO tmp_work_20002 (id) VALUES (1)", "ans-20002", recAt.Add(2*time.Second), nil, nil)
		mPrepA := mkTestMySQLPrepareMock(t, "prep-a", "SELECT id FROM tmp_work_10001 WHERE id = ?", 11, recAt.Add(3*time.Second))
		mPrepB := mkTestMySQLPrepareMock(t, "prep-b", "SELECT id FROM tmp_work_20002 WHERE id = ?", 22, recAt.Add(4*time.Second))
		allTmp := []*models.Mock{mTempSeed, mTempA, mTempB, mPrepA, mPrepB}
		mmTmp := makeExactTestMySQLManager(t, "tc-temp-num", allTmp, allTmp, allTmp, winStart, winEnd, recAt)
		coreTmp, logsTmp := observer.New(zapcore.InfoLevel)
		loggerTmp := zap.New(coreTmp)
		// Call 1 binds session pair tmp_work_20002 <-> tmp_work_98213.
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), loggerTmp, liveTestQueryReq("CREATE TEMPORARY TABLE tmp_work_98213 (id INT)"), mmTmp, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("5-digit temp table CREATE failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Call 2 (COM_QUERY) with tmp_work_98213 picks tmp_work_20002 ahead of tmp_work_10001.
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), loggerTmp, liveTestQueryReq("INSERT INTO tmp_work_98213 (id) VALUES (1)"), mmTmp, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "ans-20002" {
			t.Fatalf("session-known 5-digit temp table pair: want ans-20002, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		// Call 3 (COM_STMT_PREPARE) with tmp_work_98213 also picks tmp_work_20002 (colCount 22) ahead of tmp_work_10001 (colCount 11).
		prepCtx := &wire.DecodeContext{
			PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
			StmtIDToQuery:      make(map[uint32]string),
		}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), loggerTmp, liveTestPrepareReq("SELECT id FROM tmp_work_98213 WHERE id = ?"), mmTmp, prepCtx); err != nil || !ok {
			t.Fatalf("COM_STMT_PREPARE session-known temp table pair failed: ok=%v err=%v miss=%s", ok, err, miss)
		} else if prepOK, okP := resp.Message.(*mysql.StmtPrepareOkPacket); !okP || prepOK.NumColumns != 22 {
			t.Fatalf("COM_STMT_PREPARE session-known temp table pair: want NumColumns=22, got %#v", resp.Message)
		}
		// M4: Unclear notice keys include the statement shape, so 3 distinct
		// statement shapes (CREATE, INSERT, SELECT) emit 3 notices (1 per shape).
		if logsTmp.Len() != 3 {
			t.Fatalf("5-digit temp table notices = %d, want 3 (one per distinct statement shape)", logsTmp.Len())
		}
	})

	t.Run("notice_overflow_emits_and_more_after_64", func(t *testing.T) {
		mocks := make([]*models.Mock, 66)
		for i := 0; i < 66; i++ {
			mocks[i] = mkTestMySQLQueryMock(t, fmt.Sprintf("ov-%d", i), fmt.Sprintf("SELECT %d", i), "ok", recAt.Add(time.Duration(i)*time.Millisecond),
				map[string]string{"database": fmt.Sprintf("rec_db_%d", i)}, nil)
		}
		mm := makeExactTestMySQLManager(t, "tc-overflow", mocks, mocks, mocks, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		for i := 0; i < 66; i++ {
			if _, ok, miss, err := replayer.MatchForTest(context.Background(), logger, liveTestQueryReq(fmt.Sprintf("SELECT %d", i)), mm, &wire.DecodeContext{Database: fmt.Sprintf("live_db_%d", i)}); err != nil || !ok {
				t.Fatalf("call %d failed: ok=%v err=%v miss=%s", i, ok, err, miss)
			}
		}
		// Expect 64 individual notices + 1 final "and more" line = 65 total (66th suppressed).
		if logs.Len() != 65 {
			t.Fatalf("66 distinct notice shapes emitted %d logs, want 65 (64 + 'and more')", logs.Len())
		}
		lastMsg := logs.All()[64].Message
		if !strings.Contains(lastMsg, "and more") {
			t.Fatalf("65th notice must say 'and more', got %q", lastMsg)
		}
	})
}
