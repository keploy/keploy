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

func makeExactTestMySQLManager(t *testing.T, testName string, filtered, unfiltered, own []*models.Mock, winStart, winEnd time.Time, appNow time.Time) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(filtered, unfiltered, winStart, winEnd)
	mm.ServeExactTest(testName, own)
	if !appNow.IsZero() {
		mm.SetAppNow(func() time.Time { return appNow })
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
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
				},
				Payload: payload,
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	})
}

func mkTestMySQLExecMock(t *testing.T, name, sqlText string, params []mysql.Parameter, payload string, recAt time.Time, noise []string) *models.Mock {
	t.Helper()
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				Query: sqlText,
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						StatementID: 1,
						Parameters:  params,
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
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
		Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Query: query},
	}}
}

func liveTestExecReq(stmtID uint32, params []mysql.Parameter) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			StatementID: stmtID,
			Parameters:  params,
		},
	}}
}

// TestMySQL_FinalReview_Must1_BinarySendLongDataAndChunkSplit verifies MUST #1:
// binary COM_STMT_SEND_LONG_DATA chunks (PDF 1-chunk, PDF 3-chunk, UTF-8 split
// mid-character, re-chunked sizes) are UNCLEAR (equal bytes first, then first
// unused chunk of that ParameterID in recorded order, one notice per set),
// while differing ParameterID and plain-word UTF-8 diffs stay refused.
func TestMySQL_FinalReview_Must1_BinarySendLongDataAndChunkSplit(t *testing.T) {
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

// TestMySQL_FinalReview_Must2_MaskedPlusUnclearAndKnownPair verifies MUST #2:
// recordings with mock.Noise (redacted secrets) + another UNCLEAR field (Prisma
// cuid, bcrypt hash) are served (literal first, then known pair, then recorded
// order, with one notice), while a third column really differing is refused.
func TestMySQL_FinalReview_Must2_MaskedPlusUnclearAndKnownPair(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	const insSQL = "INSERT INTO api_keys (id, api_key, user_id) VALUES (?, ?, ?)"
	strParam := func(s string) mysql.Parameter {
		return mysql.Parameter{Type: mysql.FieldTypeString, Value: s}
	}
	intParam := func(n int64) mysql.Parameter {
		return mysql.Parameter{Type: mysql.FieldTypeLongLong, Value: n}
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
			liveTestExecReq(1, []mysql.Parameter{strParam("cm9999newcuid00001111aaaa"), strParam("sk_live_LIVE_KEY_9999"), intParam(42)}), mm, dctx); err != nil || !ok || resp.Payload != "ok-cuid" {
			t.Fatalf("redacted key + new cuid: want ok-cuid, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
		// Redacted token + new bcrypt hash -> SERVED with unclear notice.
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), logger,
			liveTestExecReq(1, []mysql.Parameter{strParam("$2b$10$abcdefghijklmnopqrstuv1234567890ABCDEFGHIJKLMNOPQRSTU"), strParam("tok_LIVE_SECRET_8888"), intParam(99)}), mm, dctx); err != nil || !ok || resp.Payload != "ok-bcrypt" {
			t.Fatalf("redacted token + new bcrypt: want ok-bcrypt, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
		if logs.Len() == 0 {
			t.Fatal("expected unclear notice for masked + bcrypt UNCLEAR serve")
		}
	})

	t.Run("known_masked_pair_wins_over_recorded_order_under_unclear", func(t *testing.T) {
		const authSQL = "INSERT INTO sessions (token, hash) VALUES (?, ?)"
		// First call binds masked placeholder tok_B -> live_B.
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
		if err != nil || !ok || resp == nil || resp.Payload != "resp-B" {
			t.Fatalf("known masked pair + UNCLEAR bcrypt: want resp-B, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})
}

// TestMySQL_FinalReview_Must3_MonthlyAndYearlyTableNames verifies MUST #3:
// YYYYMM, YYYY_MM, YYYY-MM and plain YYYY table parts are app-made ONLY when
// recorded matches RecordedAt's month/year and live matches Now's month/year;
// historical static months/years (2020_01 vs 2020_02) stay refused.
func TestMySQL_FinalReview_Must3_MonthlyAndYearlyTableNames(t *testing.T) {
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

// TestMySQL_FinalReview_Must4_PlainReadInTxAndWithSelect verifies MUST #4:
// plain READ inside a transaction (autocommit=0 SQLAlchemy / @Transactional)
// gets own last recording, then start-up copy; WITH ... SELECT and SELECT
// 'FOR UPDATE' are reads; SELECT ... FOR UPDATE / FOR SHARE stay writes.
func TestMySQL_FinalReview_Must4_PlainReadInTxAndWithSelect(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	const (
		plainSQL    = "SELECT val FROM cfg WHERE k = 'a'"
		withSQL     = "WITH c AS (SELECT k, val FROM cfg) SELECT val FROM c WHERE k = 'a'"
		litLockSQL  = "SELECT 'FOR UPDATE' AS label FROM cfg WHERE k = 'a'"
		forShareSQL = "SELECT val FROM cfg WHERE k = 'a' FOR SHARE"
	)

	bootPlain := mkTestMySQLQueryMock(t, "boot-plain", plainSQL, "boot-val", recAt.Add(-2*time.Minute), nil, nil)
	bootPlain.TestModeInfo.Lifetime = models.LifetimeSession
	ownPlain := mkTestMySQLQueryMock(t, "own-plain", plainSQL, "own-val", recAt, nil, nil)
	ownWith := mkTestMySQLQueryMock(t, "own-with", withSQL, "with-val", recAt.Add(time.Second), nil, nil)
	ownLit := mkTestMySQLQueryMock(t, "own-lit", litLockSQL, "lit-val", recAt.Add(2*time.Second), nil, nil)
	ownShare := mkTestMySQLQueryMock(t, "own-share", forShareSQL, "share-val", recAt.Add(3*time.Second), nil, nil)

	all := []*models.Mock{bootPlain, ownPlain, ownWith, ownLit, ownShare}
	own := []*models.Mock{ownPlain, ownWith, ownLit, ownShare}
	mm := makeExactTestMySQLManager(t, "tc-intx-read", all, all, own, winStart, winEnd, recAt)
	dctxTx := &wire.DecodeContext{InTx: true, AutocommitOff: true}

	// 1. Plain SELECT in tx: 1st call consumes ownPlain, 2nd call repeats ownPlain (own last recording).
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(plainSQL), mm, dctxTx); err != nil || !ok || resp.Payload != "own-val" {
		t.Fatalf("1st in-tx plain SELECT: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(plainSQL), mm, dctxTx); err != nil || !ok || resp.Payload != "own-val" {
		t.Fatalf("2nd in-tx plain SELECT: want own-val, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// 2. WITH ... SELECT in tx is treated as a read and repeats ownWith.
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(withSQL), mm, dctxTx); err != nil || !ok || resp.Payload != "with-val" {
		t.Fatalf("1st WITH SELECT: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(withSQL), mm, dctxTx); err != nil || !ok || resp.Payload != "with-val" {
		t.Fatalf("2nd WITH SELECT: want with-val, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// 3. SELECT 'FOR UPDATE' (string literal) is a read and repeats.
	if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(litLockSQL), mm, dctxTx); err != nil || !ok {
		t.Fatalf("1st SELECT 'FOR UPDATE': got ok=%v err=%v miss=%s", ok, err, miss)
	}
	if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(litLockSQL), mm, dctxTx); err != nil || !ok || resp.Payload != "lit-val" {
		t.Fatalf("2nd SELECT 'FOR UPDATE': want lit-val, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// 4. Real SELECT ... FOR SHARE stays a write: 2nd call refused.
	if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(forShareSQL), mm, dctxTx); err != nil || !ok {
		t.Fatalf("1st FOR SHARE: got ok=%v err=%v miss=%s", ok, err, miss)
	}
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(forShareSQL), mm, dctxTx); err != nil || ok {
		t.Fatalf("2nd FOR SHARE must be refused, got ok=%v err=%v", ok, err)
	}
}

// TestMySQL_FinalReview_Must5_RealColdCacheStoreTwoUsersTwoDBs verifies MUST #5
// against the REAL MockManager + DiskMocks cold-cache store from strict/keploy
// base f6c6b5759e: user comes from HandshakeResponse41.Username via connID
// (never Metadata["user"]), two users and two databases stay isolated, writes
// are never served, and plain in-tx reads ARE served from cold cache.
func TestMySQL_FinalReview_Must5_RealColdCacheStoreTwoUsersTwoDBs(t *testing.T) {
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

	// Recorded in test-1 on conn-alice-a (NO Metadata["user"] — matches real recorder!).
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
	mm.SetMocksWithWindow([]*models.Mock{hsAliceA, hsBobA}, []*models.Mock{mT2Other}, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{
		mReadAliceA.Name:  "test-1",
		mWriteAliceA.Name: "test-1",
		mT2Other.Name:     "test-2",
	}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-2", []*models.Mock{mT2Other})

	// 1. Different user (bob on db_a) must NOT get alice's cold-cache read.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "bob"}); err != nil || ok {
		t.Fatalf("cold cache leaked alice's read to bob: ok=%v err=%v", ok, err)
	}
	// 2. Different database (alice on db_b) must NOT get db_a's cold-cache read.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_b", Username: "alice"}); err != nil || ok {
		t.Fatalf("cold cache leaked db_a read to db_b: ok=%v err=%v", ok, err)
	}
	// 3. A WRITE (UPDATE) by alice on db_a must NEVER be served from cold cache.
	if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(writeSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "alice"}); err != nil || ok {
		t.Fatalf("cold cache must never serve a WRITE: ok=%v err=%v", ok, err)
	}
	// 4. Same user (alice) + same DB (db_a) inside a transaction (InTx=true) -> SERVED from real cold-cache store!
	resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(readSQL), mm, &wire.DecodeContext{Database: "db_a", Username: "alice", InTx: true})
	if err != nil || !ok || resp == nil || resp.Payload != "rate-alice-dba" {
		t.Fatalf("real cold-cache read for alice on db_a (InTx=true): want rate-alice-dba, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}
	served, notices := mm.ColdCacheStats()
	if len(served) != 1 || served[0] != mReadAliceA.Name || len(notices) == 0 {
		t.Fatalf("real MockManager ColdCacheStats = (served=%v, notices=%+v), want [%s] + notice", served, notices, mReadAliceA.Name)
	}
	// Verify ColdCacheReadPool itself was genuinely active on merged head.
	if _, active := integrations.ColdCacheReadPool(mm, models.MySQL, []string{"Q:" + readSQL}); !active {
		t.Fatal("expected real ColdCacheReadPool to be active on merged MockManager")
	}
}

// TestMySQL_FinalReview_FixAlong6789 verifies items 6, 7, 8, and 9:
// (6) LOAD DATA raw-text comparison + schema-diff notice;
// (7) COM_INIT_DB dynamic schema names;
// (8) 5,000-element reordered JSON array & SQL IN list + >=8 hex table suffix;
// (9) "and more" final notice after 64 distinct notice shapes.
func TestMySQL_FinalReview_FixAlong6789(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	t.Run("item6_load_data_raw_text_and_schema_diff_notice", func(t *testing.T) {
		mLoad := mkTestMySQLQueryMock(t, "load-a", "LOAD DATA INFILE 'a.csv' INTO TABLE items", "load-ok", recAt, map[string]string{"database": "tenant_a"}, nil)
		mm := makeExactTestMySQLManager(t, "tc-load", []*models.Mock{mLoad}, []*models.Mock{mLoad}, []*models.Mock{mLoad}, winStart, winEnd, recAt)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq("LOAD DATA INFILE 'b.csv' INTO TABLE items"), mm, &wire.DecodeContext{Database: "tenant_a"}); err != nil || ok {
			t.Fatalf("LOAD DATA a.csv vs b.csv must be REFUSED, got ok=%v err=%v", ok, err)
		}
		core, logs := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("LOAD DATA INFILE 'a.csv' INTO TABLE items"), mm, &wire.DecodeContext{Database: "tenant_b"}); err != nil || !ok {
			t.Fatalf("LOAD DATA exact text with differing schema: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, "schema") {
			t.Fatalf("expected 1 schema-diff notice, got %v", logs.All())
		}
	})

	t.Run("item7_com_init_db_dynamic_schema_name", func(t *testing.T) {
		mkInit := func(name, schema string) *models.Mock {
			return roundTripMySQLMockYAML(t, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_INIT_DB"},
							Message: &mysql.InitDBPacket{Command: 0x02, Schema: schema},
						},
					}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{}}}},
					ReqTimestampMock: recAt,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
		}
		liveInit := func(schema string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_INIT_DB"},
				Message: &mysql.InitDBPacket{Command: 0x02, Schema: schema},
			}}
		}
		mUUID := mkInit("init-uuid", "tenant_550e8400-e29b-41d4-a716-446655440001")
		mm := makeExactTestMySQLManager(t, "tc-init-dyn", []*models.Mock{mUUID}, []*models.Mock{mUUID}, []*models.Mock{mUUID}, winStart, winEnd, recAt)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveInit("tenant_6ba7b810-9dad-41d1-80b4-00c04fd43002"), mm, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("COM_INIT_DB tenant_<uuid>: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("item8_5000_reordered_json_array_in_list_and_hex_table_part", func(t *testing.T) {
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
		mJSON := mkTestMySQLExecMock(t, "json-5000", jsonSQL, []mysql.Parameter{{Type: mysql.FieldTypeString, Value: recArr.String()}}, "ok-json-5000", recAt, nil)
		mmJSON := makeExactTestMySQLManager(t, "tc-json-5000", []*models.Mock{mJSON}, []*models.Mock{mJSON}, []*models.Mock{mJSON}, winStart, winEnd, recAt)
		dctxJSON := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: jsonSQL}}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(),
			liveTestExecReq(1, []mysql.Parameter{{Type: mysql.FieldTypeString, Value: liveArr.String()}}), mmJSON, dctxJSON); err != nil || !ok || resp.Payload != "ok-json-5000" {
			t.Fatalf("5000-item reordered JSON array: want SERVED, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}

		// SQL IN list with 5,000 reordered IDs -> SERVED.
		recInSQL := "SELECT id FROM items WHERE id IN (" + recIn.String() + ")"
		liveInSQL := "SELECT id FROM items WHERE id IN (" + liveIn.String() + ")"
		mIn := mkTestMySQLQueryMock(t, "in-5000", recInSQL, "ok-in-5000", recAt, nil, nil)
		mmIn := makeExactTestMySQLManager(t, "tc-in-5000", []*models.Mock{mIn}, []*models.Mock{mIn}, []*models.Mock{mIn}, winStart, winEnd, recAt)
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveTestQueryReq(liveInSQL), mmIn, &wire.DecodeContext{}); err != nil || !ok || resp.Payload != "ok-in-5000" {
			t.Fatalf("5000-item reordered SQL IN list: want SERVED, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}

		// >=8 hex table suffix with letters+digits -> SERVED with 1 notice;
		// pure letters (deadbeef), pure digits (12345678), short hex (a1b2) -> REFUSED.
		mHex := mkTestMySQLQueryMock(t, "tbl-hex", "INSERT INTO tmp_a1b2c3d4 (id) VALUES (1)", "ok-hex", recAt, nil, nil)
		mmHex := makeExactTestMySQLManager(t, "tc-tbl-hex", []*models.Mock{mHex}, []*models.Mock{mHex}, []*models.Mock{mHex}, winStart, winEnd, recAt)
		core, logs := observer.New(zapcore.InfoLevel)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_deadbeef (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("pure-letter hex table part must be REFUSED, got ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_12345678 (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("pure-digit table part must be REFUSED, got ok=%v err=%v", ok, err)
		}
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(core), liveTestQueryReq("INSERT INTO tmp_e5f60789 (id) VALUES (1)"), mmHex, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("8+ hex table part with letters+digits: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if logs.Len() != 1 {
			t.Fatalf("8+ hex table part notices = %d, want 1", logs.Len())
		}
	})

	t.Run("item9_notice_overflow_emits_and_more_after_64", func(t *testing.T) {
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
			t.Fatalf("65th notice message = %q, want substring 'and more'", lastMsg)
		}
	})
}
