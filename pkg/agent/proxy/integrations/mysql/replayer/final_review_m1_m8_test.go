package replayer_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMySQLFinalReview_M1_ShortNonASCIIPreparedParams(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	enc := func(s string) string {
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				return base64.StdEncoding.EncodeToString([]byte(s))
			}
		}
		return s
	}

	refuseCases := []struct {
		name string
		sql  string
		rec  string
		live string
	}{
		{"cjk_names", "SELECT * FROM customers WHERE name = ?", "张伟", "李娜"},
		{"german_city_vs_ascii", "SELECT * FROM customers WHERE city = ?", "München", "Berlin"},
		{"umlaut_cities", "SELECT * FROM customers WHERE city = ?", "Köln", "Zürich"},
		{"cyrillic_cities", "SELECT * FROM customers WHERE city = ?", "Киев", "Львів"},
		{"accented_words", "SELECT * FROM customers WHERE word = ?", "café", "naïve"},
		{"cjk_korean", "SELECT * FROM customers WHERE lang = ?", "日本語", "한국어"},
		{"greek_words", "SELECT * FROM customers WHERE sym = ?", "αβγ", "δεζ"},
		{"update_non_ascii_city", "UPDATE users SET city = ? WHERE id = 7", "München", "Berlin"},
	}

	for _, tc := range refuseCases {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			recMock := mkTestMySQLExecMock(t, "m1-"+tc.name, tc.sql, []mysql.Parameter{{Type: 0xfe, Value: enc(tc.rec)}}, "wrong-row", base.Add(time.Second), nil)
			recMock.Spec.Metadata["database"] = "shop"
			mm := makeExactTestMySQLManager(t, "m1-"+tc.name, []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
			dctx := &wire.DecodeContext{
				Database:           "shop",
				StmtIDToQuery:      map[uint32]string{1: tc.sql},
				PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
			}
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: enc(tc.live)}}), mm, dctx)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("%s (%q vs %q): want REFUSED, got SERVED (%q)", tc.name, tc.rec, tc.live, okInfo(resp))
			}
		})
	}

	t.Run("refuse_in_list_non_ascii", func(t *testing.T) {
		sql := "SELECT * FROM customers WHERE name IN (?, ?)"
		recMock := mkTestMySQLExecMock(t, "m1-in", sql, []mysql.Parameter{
			{Type: 0xfe, Value: enc("张伟")},
			{Type: 0xfe, Value: enc("München")},
		}, "wrong-in", base.Add(time.Second), nil)
		recMock.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m1-in", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
		}
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: 0xfe, Value: enc("李娜")},
			{Type: 0xfe, Value: enc("München")},
		}), mm, dctx)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("IN list non-ASCII diff: want REFUSED, got SERVED (%q)", okInfo(resp))
		}
	})

	t.Run("emoji_base64_delegates_same_as_text_query", func(t *testing.T) {
		// Point 26 / DECISION Points 1,2,4,11: base64-stored emoji is decoded to
		// UTF-8 before dynamicval and gets the exact same verdict as plain text SQL
		// (no unlisted parser-side refusal rule).
		textRec := mkTestMySQLQueryMock(t, "m1-emoji-txt", "SELECT * FROM reactions WHERE emoji = '😀'", "emoji-txt", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mmTxt := makeExactTestMySQLManager(t, "m1-emoji-txt", []*models.Mock{textRec}, nil, []*models.Mock{textRec}, winStart, winEnd, base.Add(time.Minute))
		_, textOK, _, errTxt := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT * FROM reactions WHERE emoji = '🚀'"), mmTxt, &wire.DecodeContext{Database: "shop"})
		if errTxt != nil {
			t.Fatalf("text query err: %v", errTxt)
		}

		sql := "SELECT * FROM reactions WHERE emoji = ?"
		prepRec := mkTestMySQLExecMock(t, "m1-emoji-prep", sql, []mysql.Parameter{{Type: 0xfe, Value: enc("😀")}}, "emoji-prep", base.Add(time.Second), nil)
		prepRec.Spec.Metadata["database"] = "shop"
		mmPrep := makeExactTestMySQLManager(t, "m1-emoji-prep", []*models.Mock{prepRec}, nil, []*models.Mock{prepRec}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		_, prepOK, _, errPrep := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: enc("🚀")}}), mmPrep, dctx)
		if errPrep != nil {
			t.Fatalf("prep query err: %v", errPrep)
		}
		if prepOK != textOK {
			t.Fatalf("base64-decoded emoji prepared param ok=%v != plain text query ok=%v", prepOK, textOK)
		}
	})

	t.Run("serve_non_ascii_note_with_fresh_uuid", func(t *testing.T) {
		sql := "INSERT INTO audit (note) VALUES (?)"
		recNote := "Bestellung München 550e8400-e29b-41d4-a716-446655440001"
		liveNote := "Bestellung München 7c9e6679-7425-40de-944b-e07fc1f90ae1"
		recMock := mkTestMySQLExecMock(t, "m1-note", sql, []mysql.Parameter{{Type: 0xfe, Value: enc(recNote)}}, "note-ok", base.Add(time.Second), nil)
		recMock.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m1-note", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: enc(liveNote)}}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "note-ok" {
			t.Fatalf("non-ASCII note with fresh uuid: want SERVED note-ok, got ok=%v info=%q err=%v", ok, okInfo(resp), err)
		}
	})

	t.Run("serve_binary16_uuid_unchanged", func(t *testing.T) {
		sql := "INSERT INTO items (id) VALUES (?)"
		recUUIDBytes := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x01}
		liveUUIDBytes := []byte{0x7c, 0x9e, 0x66, 0x79, 0x74, 0x25, 0x40, 0xde, 0x94, 0x4b, 0xe0, 0x7f, 0xc1, 0xf9, 0x0a, 0xe1}
		recMock := mkTestMySQLExecMock(t, "m1-bin16", sql, []mysql.Parameter{{Type: 0xfe, Value: base64.StdEncoding.EncodeToString(recUUIDBytes)}}, "bin16-ok", base.Add(time.Second), nil)
		recMock.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m1-bin16", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: base64.StdEncoding.EncodeToString(liveUUIDBytes)}}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "bin16-ok" {
			t.Fatalf("BINARY(16) uuid: want SERVED bin16-ok, got ok=%v info=%q err=%v", ok, okInfo(resp), err)
		}
	})

	t.Run("random_9byte_ascii_base64_token_stays_unchanged_and_served", func(t *testing.T) {
		sql := "INSERT INTO tokens (tok) VALUES (?)"
		// 12-char base64 strings that decode to 9 pure-ASCII bytes (e.g. "k9X2mP4qR" vs "v7B8nL3wZ")
		// must NOT be turned into ASCII text by M1 (non-ASCII guard), staying opaque base64 tokens.
		tok1 := base64.StdEncoding.EncodeToString([]byte("k9X2mP4qR"))
		tok2 := base64.StdEncoding.EncodeToString([]byte("v7B8nL3wZ"))
		recMock := mkTestMySQLExecMock(t, "m1-b64ascii", sql, []mysql.Parameter{{Type: 0xfe, Value: tok1}}, "b64-ok", base.Add(time.Second), nil)
		recMock.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m1-b64ascii", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: tok2}}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "b64-ok" {
			t.Fatalf("random 9-byte ASCII base64 token: want SERVED b64-ok, got ok=%v info=%q err=%v", ok, okInfo(resp), err)
		}
	})
}

func TestMySQLFinalReview_M2_FirstFitUnclearAndJSONPayload(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	t.Run("snowflake_19digit_unclear_200_writes_in_recorded_order", func(t *testing.T) {
		const n = 200
		sql := "INSERT INTO events_sf (id, kind) VALUES (?, ?)"
		own := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			sf := fmt.Sprintf("187148293047182%04d", i+1)
			m := mkTestMySQLExecMock(t, fmt.Sprintf("m2-sf-%d", i), sql, []mysql.Parameter{
				{Type: 0xfe, Value: sf},
				{Type: 0xfe, Value: "order"},
			}, fmt.Sprintf("sf-%d", i), base.Add(time.Duration(i)*time.Millisecond), nil)
			m.Spec.Metadata["database"] = "shop"
			own = append(own, m)
		}
		mm := makeExactTestMySQLManager(t, "m2-sf", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
		}
		for i := 0; i < n; i++ {
			liveSF := fmt.Sprintf("199259304158293%04d", i+1)
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
				{Type: 0xfe, Value: liveSF},
				{Type: 0xfe, Value: "order"},
			}), mm, dctx)
			if err != nil || !ok || okInfo(resp) != fmt.Sprintf("sf-%d", i) {
				t.Fatalf("snowflake call %d: got (%q, %v, %v), want sf-%d", i, okInfo(resp), ok, err, i)
			}
		}
	})

	t.Run("json_payload_200_writes_and_under32_non_index_path", func(t *testing.T) {
		for _, n := range []int{20, 200} {
			t.Run(fmt.Sprintf("n_%d", n), func(t *testing.T) {
				sql := "INSERT INTO outbox_json (id, payload) VALUES (?, ?)"
				own := make([]*models.Mock, 0, n)
				for i := 0; i < n; i++ {
					recUUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
					recTS := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
					recJSON := fmt.Sprintf(`{"eventId":"%s","createdAt":"%s","kind":"outbox","seq":1}`, recUUID, recTS)
					m := mkTestMySQLExecMock(t, fmt.Sprintf("m2-json-%d-%d", n, i), sql, []mysql.Parameter{
						{Type: 0xfe, Value: recUUID},
						{Type: 0xfe, Value: recJSON},
					}, fmt.Sprintf("json-%d", i), base.Add(time.Duration(i)*time.Millisecond), nil)
					m.Spec.Metadata["database"] = "shop"
					own = append(own, m)
				}
				mm := makeExactTestMySQLManager(t, fmt.Sprintf("m2-json-%d", n), own, nil, own, winStart, winEnd, base.Add(time.Minute))
				dctx := &wire.DecodeContext{
					Database:           "shop",
					StmtIDToQuery:      map[uint32]string{1: sql},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
				}
				for i := 0; i < n; i++ {
					liveUUID := fmt.Sprintf("7c9e6679-7425-40de-944b-%012d", i+10001)
					liveTS := base.Add(24*time.Hour + time.Duration(i)*time.Second).Format(time.RFC3339)
					liveJSON := fmt.Sprintf(`{"seq":1,"kind":"outbox","createdAt":"%s","eventId":"%s"}`, liveTS, liveUUID)
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
						{Type: 0xfe, Value: liveUUID},
						{Type: 0xfe, Value: liveJSON},
					}), mm, dctx)
					if err != nil || !ok || okInfo(resp) != fmt.Sprintf("json-%d", i) {
						t.Fatalf("json call %d (n=%d): got (%q, %v, %v), want json-%d", i, n, okInfo(resp), ok, err, i)
					}
				}
			})
		}
	})
}

func TestMySQLFinalReview_M3_BatchInsertOver64Rows(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	const nRows = 100
	buildBatch := func(uuidPrefix string, amounts []int) string {
		var sb strings.Builder
		sb.WriteString("INSERT INTO batch_items (id, amount) VALUES ")
		for i := 0; i < nRows; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "('%s-%012d', %d)", uuidPrefix, i+1, amounts[i])
		}
		return sb.String()
	}

	baseAmounts := make([]int, nRows)
	for i := range baseAmounts {
		baseAmounts[i] = 100 + i
	}
	recSQL := buildBatch("550e8400-e29b-41d4-a716", baseAmounts)

	t.Run("100_rows_in_order_new_uuids_served_without_unordered_limit_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		liveSQL := buildBatch("7c9e6679-7425-40de-944b", baseAmounts)
		recMock := mkTestMySQLQueryMock(t, "m3-ordered", recSQL, "batch-100-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "m3-ordered", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		resp, ok, _, err := replayer.MatchForTest(ctx, logger, liveQueryReq(liveSQL), mm, &wire.DecodeContext{Database: "shop"})
		if err != nil || !ok || okInfo(resp) != "batch-100-ok" {
			t.Fatalf("100 rows in order: want SERVED, got ok=%v info=%q err=%v", ok, okInfo(resp), err)
		}
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear") {
				t.Fatalf("100 rows in order must NOT emit unclear/unordered_limit_exceeded notice, got: %s %v", e.Message, e.ContextMap())
			}
		}
	})

	t.Run("100_rows_two_changed_amounts_refused", func(t *testing.T) {
		badAmounts := append([]int(nil), baseAmounts...)
		badAmounts[10] = 99999
		badAmounts[75] = 88888
		liveSQL := buildBatch("7c9e6679-7425-40de-944b", badAmounts)
		recMock := mkTestMySQLQueryMock(t, "m3-diff2", recSQL, "wrong-batch", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "m3-diff2", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSQL), mm, &wire.DecodeContext{Database: "shop"})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("100 rows with 2 changed amounts: want REFUSED, got SERVED (%q)", okInfo(resp))
		}
	})

	t.Run("100_rows_two_rows_swapped_served", func(t *testing.T) {
		swappedAmounts := append([]int(nil), baseAmounts...)
		swappedAmounts[10], swappedAmounts[75] = swappedAmounts[75], swappedAmounts[10]
		liveSQL := buildBatch("7c9e6679-7425-40de-944b", swappedAmounts)
		recMock := mkTestMySQLQueryMock(t, "m3-swap2", recSQL, "swap-100-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "m3-swap2", []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSQL), mm, &wire.DecodeContext{Database: "shop"})
		if err != nil || !ok || okInfo(resp) != "swap-100-ok" {
			t.Fatalf("100 rows with 2 rows swapped: want SERVED, got ok=%v info=%q err=%v", ok, okInfo(resp), err)
		}
	})
}

func TestMySQLFinalReview_M4_NoticeKeysSpentReadAndProbeSilent(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	t.Run("unclear_notice_key_includes_statement_shape", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		sqlA := "SELECT * FROM alpha_items WHERE code = ?"
		sqlB := "SELECT * FROM beta_items WHERE code = ?"
		mA := mkTestMySQLExecMock(t, "m4-a", sqlA, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}, "row-a", base.Add(1*time.Second), nil)
		mA.Spec.Metadata["database"] = "shop"
		mB := mkTestMySQLExecMock(t, "m4-b", sqlB, []mysql.Parameter{{Type: 0xfe, Value: "ORD-2001"}}, "row-b", base.Add(2*time.Second), nil)
		mB.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m4-shape", []*models.Mock{mA, mB}, nil, []*models.Mock{mA, mB}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database: "shop",
			StmtIDToQuery: map[uint32]string{
				1: sqlA,
				2: sqlB,
			},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: 1},
				2: {StatementID: 2, NumParams: 1},
			},
		}
		_, okA, _, errA := replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1002"}}), mm, dctx)
		_, okB, _, errB := replayer.MatchForTest(ctx, logger, liveExecReq(2, []mysql.Parameter{{Type: 0xfe, Value: "ORD-2002"}}), mm, dctx)
		if errA != nil || !okA || errB != nil || !okB {
			t.Fatalf("both unclear statements must serve: A=(%v,%v) B=(%v,%v)", okA, errA, okB, errB)
		}
		unclearNotices := 0
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear changing value") {
				unclearNotices++
				if strings.Contains(e.Message, "served unique MySQL recording") {
					t.Fatalf("unclear notice wording must say first fitting, not unique: %q", e.Message)
				}
			}
		}
		if unclearNotices != 2 {
			t.Fatalf("want 2 distinct unclear notices (one per statement shape), got %d", unclearNotices)
		}
	})

	t.Run("extra_read_with_other_id_emits_notice_and_probe_leaves_no_trace", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		sql := "SELECT * FROM orders WHERE order_no = ?"
		m1 := mkTestMySQLExecMock(t, "m4-ord-1", sql, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}, "ord-1001-row", base.Add(time.Second), nil)
		m1.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m4-spent-read", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		// Call 1: exact ORD-1001 consumes m1.
		r1, ok1, _, err1 := replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "ord-1001-row" {
			t.Fatalf("call 1 ORD-1001: got (%q, %v, %v), want ord-1001-row", okInfo(r1), ok1, err1)
		}
		// Call 2: extra read with ORD-1002 hits Door (d) spent-read fallback -> MUST emit a notice!
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1002"}}), mm, dctx)
		if err2 != nil || !ok2 || okInfo(r2) != "ord-1001-row" {
			t.Fatalf("call 2 ORD-1002: got (%q, %v, %v), want ord-1001-row", okInfo(r2), ok2, err2)
		}
		foundSpentNotice := false
		for _, e := range logs.All() {
			if strings.Contains(strings.ToLower(e.Message), "already-used") || strings.Contains(strings.ToLower(e.Message), "already used") {
				foundSpentNotice = true
			}
		}
		if !foundSpentNotice {
			t.Fatalf("extra read with another id serving spent recording must emit a notice, got logs=%v", logs.All())
		}
	})

	t.Run("probe_never_consumes_unclear_notice_key", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		sql := "SELECT * FROM invoices WHERE ref = ?"
		m1 := mkTestMySQLExecMock(t, "m4-p1", sql, []mysql.Parameter{{Type: 0xfe, Value: "INV-1001"}}, "inv-1", base.Add(1*time.Second), nil)
		m1.Spec.Metadata["database"] = "shop"
		m2 := mkTestMySQLExecMock(t, "m4-p2", sql, []mysql.Parameter{{Type: 0xfe, Value: "INV-1002"}}, "inv-2", base.Add(2*time.Second), nil)
		m2.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "m4-probe", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		// Exact call 1 consumes m1, exact call 2 consumes m2; then extra read INV-9999 probes ownRepeats (drifted unclear) before returning spent recording.
		_, _, _, _ = replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "INV-1001"}}), mm, dctx)
		_, _, _, _ = replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "INV-1002"}}), mm, dctx)
		before := replayer.MySQLDynamicNoticeCount(mm)
		if before != 0 {
			t.Fatalf("expected 0 notices after exact calls, got %d", before)
		}
		_, ok3, _, _ := replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "INV-9999"}}), mm, dctx)
		if !ok3 {
			t.Fatalf("expected extra read INV-9999 to be served by spent fallback")
		}
		// Ensure probe did NOT burn the unclear notice key — only the spent-read notice key (1) may be recorded.
		if got := replayer.MySQLDynamicNoticeCount(mm); got != 1 {
			t.Fatalf("probe burned extra notice keys: MySQLDynamicNoticeCount=%d, want 1 (spent-read only); logs=%v", got, logs.All())
		}
	})
}

func TestMySQLFinalReview_M5_TupleInLists(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	t.Run("literal_tuples_swapped_served_diff_or_cell_swap_refused", func(t *testing.T) {
		recSQL := "SELECT * FROM cart WHERE (user_id, item_id) IN ((1, 10), (2, 20))"
		cases := []struct {
			name    string
			liveSQL string
			wantOK  bool
		}{
			{"swapped_tuples", "SELECT * FROM cart WHERE (user_id, item_id) IN ((2, 20), (1, 10))", true},
			{"different_tuple", "SELECT * FROM cart WHERE (user_id, item_id) IN ((1, 10), (2, 99))", false},
			{"cells_swapped_inside_tuple", "SELECT * FROM cart WHERE (user_id, item_id) IN ((10, 1), (2, 20))", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recMock := mkTestMySQLQueryMock(t, "m5-lit-"+tc.name, recSQL, "tuple-lit-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
				mm := makeExactTestMySQLManager(t, "m5-lit-"+tc.name, []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
				_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.liveSQL), mm, &wire.DecodeContext{Database: "shop"})
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok != tc.wantOK {
					t.Fatalf("%s: got ok=%v, want %v", tc.name, ok, tc.wantOK)
				}
			})
		}
	})

	t.Run("prepared_tuples_swapped_served_diff_or_cell_swap_refused", func(t *testing.T) {
		sql := "SELECT * FROM cart WHERE (user_id, item_id) IN ((?, ?), (?, ?))"
		recParams := []mysql.Parameter{
			{Type: 0x03, Value: int32(1)}, {Type: 0x03, Value: int32(10)},
			{Type: 0x03, Value: int32(2)}, {Type: 0x03, Value: int32(20)},
		}
		cases := []struct {
			name   string
			params []mysql.Parameter
			wantOK bool
		}{
			{"swapped_tuples", []mysql.Parameter{
				{Type: 0x03, Value: int32(2)}, {Type: 0x03, Value: int32(20)},
				{Type: 0x03, Value: int32(1)}, {Type: 0x03, Value: int32(10)},
			}, true},
			{"different_tuple", []mysql.Parameter{
				{Type: 0x03, Value: int32(1)}, {Type: 0x03, Value: int32(10)},
				{Type: 0x03, Value: int32(2)}, {Type: 0x03, Value: int32(99)},
			}, false},
			{"cells_swapped_inside_tuple", []mysql.Parameter{
				{Type: 0x03, Value: int32(10)}, {Type: 0x03, Value: int32(1)},
				{Type: 0x03, Value: int32(2)}, {Type: 0x03, Value: int32(20)},
			}, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recMock := mkTestMySQLExecMock(t, "m5-prep-"+tc.name, sql, recParams, "tuple-prep-ok", base.Add(time.Second), nil)
				recMock.Spec.Metadata["database"] = "shop"
				mm := makeExactTestMySQLManager(t, "m5-prep-"+tc.name, []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
				dctx := &wire.DecodeContext{
					Database:           "shop",
					StmtIDToQuery:      map[uint32]string{1: sql},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 4}},
				}
				_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, tc.params), mm, dctx)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok != tc.wantOK {
					t.Fatalf("%s: got ok=%v, want %v", tc.name, ok, tc.wantOK)
				}
			})
		}
	})
}

func TestMySQLFinalReview_M6_DoubleQuotedWriteValues(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	cases := []struct {
		name    string
		recSQL  string
		liveSQL string
		wantOK  bool
	}{
		{
			"insert_uuid_double_quotes_served",
			`INSERT INTO orders (id, note) VALUES ("550e8400-e29b-41d4-a716-446655440001", "x")`,
			`INSERT INTO orders (id, note) VALUES ("7c9e6679-7425-40de-944b-e07fc1f90ae1", "x")`,
			true,
		},
		{
			"update_uuid_double_quotes_served",
			`UPDATE orders SET id = "550e8400-e29b-41d4-a716-446655440001" WHERE note = "x"`,
			`UPDATE orders SET id = "7c9e6679-7425-40de-944b-e07fc1f90ae1" WHERE note = "x"`,
			true,
		},
		{
			"delete_uuid_double_quotes_served",
			`DELETE FROM orders WHERE id = "550e8400-e29b-41d4-a716-446655440001" AND note = "x"`,
			`DELETE FROM orders WHERE id = "7c9e6679-7425-40de-944b-e07fc1f90ae1" AND note = "x"`,
			true,
		},
		{
			"insert_different_plain_word_double_quotes_refused",
			`INSERT INTO orders (id, note) VALUES ("550e8400-e29b-41d4-a716-446655440001", "alpha")`,
			`INSERT INTO orders (id, note) VALUES ("7c9e6679-7425-40de-944b-e07fc1f90ae1", "beta")`,
			false,
		},
		{
			"insert_different_table_double_quotes_refused",
			`INSERT INTO "orders" (id, note) VALUES ("550e8400-e29b-41d4-a716-446655440001", "x")`,
			`INSERT INTO "users" (id, note) VALUES ("7c9e6679-7425-40de-944b-e07fc1f90ae1", "x")`,
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recMock := mkTestMySQLQueryMock(t, "m6-"+tc.name, tc.recSQL, "dq-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
			mm := makeExactTestMySQLManager(t, "m6-"+tc.name, []*models.Mock{recMock}, nil, []*models.Mock{recMock}, winStart, winEnd, base.Add(time.Minute))
			_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.liveSQL), mm, &wire.DecodeContext{Database: "shop"})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("%s: got ok=%v, want %v", tc.name, ok, tc.wantOK)
			}
		})
	}
}

func TestMySQLFinalReview_M7_DescribeExplainReadCallWrite(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	cases := []struct {
		name     string
		sql      string
		wantRead bool
	}{
		{"desc_table_is_read", "DESC users", true},
		{"describe_table_is_read", "DESCRIBE users", true},
		{"explain_table_is_read", "EXPLAIN users", true},
		{"explain_select_is_read", "EXPLAIN SELECT * FROM users WHERE id = 1", true},
		{"explain_format_json_select_is_read", "EXPLAIN FORMAT=JSON SELECT * FROM users WHERE id = 1", true},
		{"explain_insert_stays_write", "EXPLAIN INSERT INTO users (id) VALUES (1)", false},
		{"explain_update_stays_write", "EXPLAIN UPDATE users SET name = 'a' WHERE id = 1", false},
		{"explain_delete_stays_write", "EXPLAIN DELETE FROM users WHERE id = 1", false},
		{"explain_select_for_update_stays_write", "EXPLAIN SELECT * FROM users WHERE id = 1 FOR UPDATE", false},
		{"call_stays_write", "CALL create_order('1')", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1 own recording, called TWICE: reads get Door (b) repeat (ok=true),
			// writes are refused on the 2nd call (ok=false).
			own := mkTestMySQLQueryMock(t, "m7-own-"+tc.name, tc.sql, "m7-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
			mm := makeExactTestMySQLManager(t, "m7-"+tc.name, []*models.Mock{own}, nil, []*models.Mock{own}, winStart, winEnd, base.Add(time.Minute))
			dctx := &wire.DecodeContext{Database: "shop"}
			_, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.sql), mm, dctx)
			if err1 != nil || !ok1 {
				t.Fatalf("%s (%q): call 1 got ok=%v err=%v, want true", tc.name, tc.sql, ok1, err1)
			}
			_, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.sql), mm, dctx)
			if err2 != nil {
				t.Fatalf("%s (%q): call 2 unexpected err=%v", tc.name, tc.sql, err2)
			}
			if ok2 != tc.wantRead {
				t.Fatalf("%s (%q): repeat call 2 got ok=%v, want %v", tc.name, tc.sql, ok2, tc.wantRead)
			}
		})
	}
}

func TestMySQLFinalReview_Point30_TwoRecordedLoginsOneLiveLogin(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	t.Run("write_two_logins_live_twice_both_served_third_refused", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		q := "INSERT INTO audit_log (msg) VALUES ('boot')"
		mApp := mkTestMySQLQueryMock(t, "p30-w-app", q, "w-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPG := mkTestMySQLQueryMock(t, "p30-w-pg", q, "w-pg", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mm := makeExactTestMySQLManager(t, "p30-write", []*models.Mock{mApp, mPG}, nil, []*models.Mock{mApp, mPG}, winStart, winEnd, base.Add(time.Minute))
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}

		r1, ok1, _, err1 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err1 != nil || !ok1 || okInfo(r1) != "w-pg" {
			t.Fatalf("write call 1 as postgres = (%q, %v, %v), want w-pg", okInfo(r1), ok1, err1)
		}
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err2 != nil || !ok2 || okInfo(r2) != "w-app" {
			t.Fatalf("write call 2 as postgres = (%q, %v, %v), want w-app (other login served before refusal)", okInfo(r2), ok2, err2)
		}
		r3, ok3, _, err3 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err3 != nil || ok3 {
			t.Fatalf("write call 3 as postgres = (%q, %v, %v), want REFUSED", okInfo(r3), ok3, err3)
		}
		foundUserNotice := false
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "login user differs") {
				foundUserNotice = true
			}
		}
		if !foundUserNotice {
			t.Fatalf("expected one user-diff notice when write call 2 served app_user for postgres")
		}
	})

	t.Run("read_twice_as_postgres_with_app_user_unused_returns_own_repeat", func(t *testing.T) {
		q := "SELECT role FROM current_user_info WHERE id = 1"
		mApp := mkTestMySQLQueryMock(t, "p30-r-app", q, "rows-app-user", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPG := mkTestMySQLQueryMock(t, "p30-r-pg", q, "rows-postgres", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mm := makeExactTestMySQLManager(t, "p30-read", []*models.Mock{mApp, mPG}, nil, []*models.Mock{mApp, mPG}, winStart, winEnd, base.Add(time.Minute))
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}

		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, pgCtx)
		if err1 != nil || !ok1 || okInfo(r1) != "rows-postgres" {
			t.Fatalf("read call 1 as postgres = (%q, %v, %v), want rows-postgres", okInfo(r1), ok1, err1)
		}
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, pgCtx)
		if err2 != nil || !ok2 || okInfo(r2) != "rows-postgres" {
			t.Fatalf("read call 2 as postgres = (%q, %v, %v), want own repeat rows-postgres (never app_user's rows)", okInfo(r2), ok2, err2)
		}
	})
}

func TestMySQLFinalReview_CC2AndPoints31_32_37(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	// cc2 Blocker 1: >=32 own prepared recordings with YAML-reloaded int(7) and
	// dates, called live with Node mysql2 float64(7) in reverse order -> must
	// hit exact matching day, NOT swap day 03 with day 01.
	t.Run("cc2_blocker1_mysql2_float64_vs_int_35_mocks_reverse_order", func(t *testing.T) {
		const sql = "SELECT total FROM daily_sales WHERE tenant_id = ? AND day = ?"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			day := fmt.Sprintf("2026-12-%02d", (i%28)+1)
			if i >= 28 {
				day = fmt.Sprintf("2026-11-%02d", (i-28)+1)
			}
			m := mkTestMySQLExecMock(t, fmt.Sprintf("cc2-b1-%02d", i), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeDouble), Value: int(7)},
				{Type: uint16(mysql.FieldTypeString), Value: day},
			}, "day-"+day, base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "cc2-b1", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
		}
		// First warm the own-test index with 1 drifted call (a different day),
		// then verify float64(7)+day 03 BEFORE day 01 hits the exact day via
		// Step 1's canonical numeric hash (never swapped with day 01).
		_, okWarm, _, errWarm := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-10-15"},
		}), mm, dctx)
		if errWarm != nil || !okWarm {
			t.Fatalf("warm-up drifted call failed: ok=%v err=%v", okWarm, errWarm)
		}
		// Call day 05 BEFORE day 02 with float64(7): must get day-2026-12-05, not day-2026-12-02!
		r5, ok5, miss5, err5 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-05"},
		}), mm, dctx)
		if err5 != nil || !ok5 || okInfo(r5) != "day-2026-12-05" {
			t.Fatalf("live float64(7)+2026-12-05 = (%q, %v, %v, miss=%s), want day-2026-12-05", okInfo(r5), ok5, err5, miss5)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-02"},
		}), mm, dctx)
		if err2 != nil || !ok2 || okInfo(r2) != "day-2026-12-02" {
			t.Fatalf("live float64(7)+2026-12-02 = (%q, %v, %v, miss=%s), want day-2026-12-02", okInfo(r2), ok2, err2, miss2)
		}
	})

	// cc2 Blocker 3 (Decision Point 3): JSON object keyed by two 8-char
	// customAlphabet IDs where one recorded key happens to have no digits
	// (looks like a word) must NOT be falsely refused with json_missing_key.
	t.Run("cc2_blocker3_json_object_short_id_without_digits_served", func(t *testing.T) {
		const sql = "INSERT INTO docs (payload) VALUES (?)"
		recJSON := `{"mxprtwab":1,"k9m2p4q8":2}`
		liveJSON := `{"z3v7n1c5":1,"b4d8f2h6":2}`
		m := mkTestMySQLExecMock(t, "cc2-b3", sql, []mysql.Parameter{{Type: 0xfe, Value: recJSON}}, "b3-ok", base.Add(time.Second), nil)
		m.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "cc2-b3", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: liveJSON}}), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "b3-ok" {
			t.Fatalf("JSON object short-id keys with one all-alpha key: want SERVED b3-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	// R1 Blocker #1: >=32 masked COM_QUERY recordings where a non-masked column
	// drifts (amount=999 vs 100) must be REFUSED on the fast path.
	t.Run("r1_blocker1_masked_com_query_non_masked_amount_drift_refused", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			q := "INSERT INTO payments (token, amount) VALUES ('[REDACTED]', 100)"
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("r1-b1-%02d", i), q, "pay-ok", base.Add(time.Duration(i+1)*time.Second), map[string]string{"database": "shop"}, nil)
			m.Noise = []string{"^\\[REDACTED\\]$"}
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "r1-b1", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
		// Warm own-test index with 1 valid masked call (amount=100), then send
		// drifted amount=999 so Mode 1 in own_test_index is exercised directly.
		if _, okW, _, errW := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO payments (token, amount) VALUES ('live-tok-01', 100)"), mm, &wire.DecodeContext{Database: "shop"}); errW != nil || !okW {
			t.Fatalf("valid masked COM_QUERY warm-up failed: ok=%v err=%v", okW, errW)
		}
		_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO payments (token, amount) VALUES ('live-tok-99', 999)"), mm, &wire.DecodeContext{Database: "shop"})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("masked COM_QUERY with drifted non-masked amount (999 vs 100): want REFUSED, got SERVED")
		}
	})

	// Point 31: Unknown counts as the one known login (recorded order stays)
	// when only 1 known login exists; when 2 distinct known logins exist,
	// same known ranks first, then Unknown, then the other known login.
	t.Run("point31_unknown_login_one_known_vs_two_known", func(t *testing.T) {
		q := "SELECT v FROM cfg WHERE k = 'a'"
		// Case A: 1 known DB ("shop") + Unknown -> recorded order [unknown, shop] stays 1, 2.
		mUnkA := mkTestMySQLQueryMock(t, "p31-a1", q, "unk-first", base.Add(1*time.Second), map[string]string{"databaseUnknown": "true"}, nil)
		mShopA := mkTestMySQLQueryMock(t, "p31-a2", q, "shop-second", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmA := makeExactTestMySQLManager(t, "p31-a", []*models.Mock{mUnkA, mShopA}, nil, []*models.Mock{mUnkA, mShopA}, winStart, winEnd, base.Add(time.Minute))
		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mmA, &wire.DecodeContext{Database: "shop"})
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mmA, &wire.DecodeContext{Database: "shop"})
		if err1 != nil || !ok1 || okInfo(r1) != "unk-first" || err2 != nil || !ok2 || okInfo(r2) != "shop-second" {
			t.Fatalf("Point 31 (1 known DB): got (%q,%v) then (%q,%v), want unk-first then shop-second", okInfo(r1), ok1, okInfo(r2), ok2)
		}

		// Case B: 2 known logins ("app_user", "postgres") + Unknown recorded as
		// [Unknown, app_user, postgres], live write as "postgres" 3 times ->
		// order MUST be postgres (0), Unknown (1), app_user (2).
		wq := "INSERT INTO jobs (k) VALUES ('a')"
		mUnkB := mkTestMySQLQueryMock(t, "p31-b1", wq, "b-unk", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mAppB := mkTestMySQLQueryMock(t, "p31-b2", wq, "b-app", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPGB := mkTestMySQLQueryMock(t, "p31-b3", wq, "b-pg", base.Add(3*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mmB := makeExactTestMySQLManager(t, "p31-b", []*models.Mock{mUnkB, mAppB, mPGB}, nil, []*models.Mock{mUnkB, mAppB, mPGB}, winStart, winEnd, base.Add(time.Minute))
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}
		b1, bok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		b2, bok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		b3, bok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		if !bok1 || okInfo(b1) != "b-pg" || !bok2 || okInfo(b2) != "b-unk" || !bok3 || okInfo(b3) != "b-app" {
			t.Fatalf("Point 31 (2 known logins): got (%q,%v), (%q,%v), (%q,%v); want b-pg, b-unk, b-app",
				okInfo(b1), bok1, okInfo(b2), bok2, okInfo(b3), bok3)
		}
	})

	// Point 32: keploy mock replay without SDK/mapping (SetExactMatching(true),
	// NO ServeExactTest / no open test): another login than recorded serves
	// BOTH a read AND a write with one notice (never refuses).
	t.Run("point32_exact_matching_no_open_test_other_login_serves_read_and_write", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		rq := "SELECT name FROM users WHERE id = 7"
		wq := "INSERT INTO events (kind) VALUES ('login')"
		mRead := mkTestMySQLQueryMock(t, "p32-read", rq, "read-ok", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mWrite := mkTestMySQLQueryMock(t, "p32-write", wq, "write-ok", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{mRead, mWrite}, nil, winStart, winEnd)

		ciCtx := &wire.DecodeContext{Database: "shop", Username: "ci_runner"}
		rr, rok, rmiss, rerr := replayer.MatchForTest(ctx, logger, liveQueryReq(rq), mm, ciCtx)
		if rerr != nil || !rok || okInfo(rr) != "read-ok" {
			t.Fatalf("Point 32 read under other login without open test: got (%q,%v,%v,miss=%s), want read-ok", okInfo(rr), rok, rerr, rmiss)
		}
		wr, wok, wmiss, werr := replayer.MatchForTest(ctx, logger, liveQueryReq(wq), mm, ciCtx)
		if werr != nil || !wok || okInfo(wr) != "write-ok" {
			t.Fatalf("Point 32 write under other login without open test: got (%q,%v,%v,miss=%s), want write-ok", okInfo(wr), wok, werr, wmiss)
		}
		foundP32Notice := false
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "login user differs") {
				foundP32Notice = true
			}
		}
		if !foundP32Notice {
			t.Fatalf("Point 32: expected one user-diff notice when serving other login without open test")
		}
	})

	// R1 Blocker #1: >=32 masked COM_STMT_EXECUTE recordings must emit masked-serve
	// notice on valid live secret AND refuse empty live secret "" against [REDACTED].
	t.Run("r1_blocker1_masked_exec_usedmask_and_empty_secret_refused", func(t *testing.T) {
		const sql = "INSERT INTO tokens (secret, kind) VALUES (?, ?)"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			m := mkTestMySQLExecMock(t, fmt.Sprintf("r1-exec-mask-%02d", i), sql, []mysql.Parameter{
				{Type: 0xfe, Value: "[REDACTED]"},
				{Type: 0xfe, Value: "sync"},
			}, "mask-exec-ok", base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			m.Noise = []string{"^\\[REDACTED\\]$"}
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "r1-exec-mask", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
		}
		// Call 1 warms ownIdx; call 2 hits ownIdx Mode 1 with valid secret; call 3 sends "" (MUST be refused!).
		for ci := 0; ci < 2; ci++ {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
				{Type: 0xfe, Value: fmt.Sprintf("live-secret-%d", ci)},
				{Type: 0xfe, Value: "sync"},
			}), mm, dctx)
			if err != nil || !ok || okInfo(resp) != "mask-exec-ok" {
				t.Fatalf("masked exec call %d failed: ok=%v info=%q err=%v miss=%s", ci, ok, okInfo(resp), err, miss)
			}
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: 0xfe, Value: ""},
			{Type: 0xfe, Value: "sync"},
		}), mm, dctx); err != nil || ok {
			t.Fatalf("masked exec with empty live secret: want REFUSED, got ok=%v err=%v", ok, err)
		}
	})

	// Points 30 & 31 (cc1 Blocker C):
	// (a) [Unknown: pending, app_user: done] (only ONE known login) polled twice
	//     as postgres -> serves "pending", then "done" (recorded order stays).
	// (b) [Unknown: unk, app_user: app, postgres: pg] (TWO known logins) polled
	//     three times as postgres -> serves "pg" (step 1), "unk" (step 2), then
	//     repeats "unk" (step 3), NEVER "app" (step 4).
	t.Run("points30_31_unknown_one_known_vs_two_known_read_polling", func(t *testing.T) {
		q := "SELECT status FROM jobs WHERE id = 42"
		mUnk1 := mkTestMySQLQueryMock(t, "p30-1k-unk", q, "pending", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mApp1 := mkTestMySQLQueryMock(t, "p30-1k-app", q, "done", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mm1 := makeExactTestMySQLManager(t, "p30-1k", []*models.Mock{mUnk1, mApp1}, nil, []*models.Mock{mUnk1, mApp1}, winStart, winEnd, base.Add(time.Minute))
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}
		a1, aok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm1, pgCtx)
		a2, aok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm1, pgCtx)
		if !aok1 || okInfo(a1) != "pending" || !aok2 || okInfo(a2) != "done" {
			t.Fatalf("1-known [Unknown, app_user] polled as postgres = (%q/%v, %q/%v), want (pending, done)", okInfo(a1), aok1, okInfo(a2), aok2)
		}

		mUnk2 := mkTestMySQLQueryMock(t, "p30-2k-unk", q, "rows-unknown", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mApp2 := mkTestMySQLQueryMock(t, "p30-2k-app", q, "rows-app-user", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPG2 := mkTestMySQLQueryMock(t, "p30-2k-pg", q, "rows-postgres", base.Add(3*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mm2 := makeExactTestMySQLManager(t, "p30-2k", []*models.Mock{mUnk2, mApp2, mPG2}, nil, []*models.Mock{mUnk2, mApp2, mPG2}, winStart, winEnd, base.Add(time.Minute))
		b1, bok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		b2, bok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		b3, bok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		if !bok1 || okInfo(b1) != "rows-postgres" || !bok2 || okInfo(b2) != "rows-unknown" || !bok3 || okInfo(b3) != "rows-unknown" {
			t.Fatalf("2-known [Unknown, app_user, postgres] polled 3x as postgres = (%q/%v, %q/%v, %q/%v), want (rows-postgres, rows-unknown, rows-unknown)",
				okInfo(b1), bok1, okInfo(b2), bok2, okInfo(b3), bok3)
		}
	})

	// cc2 Blocker A: [unknown: NEW, orders: PAID] for SELECT status PLUS an
	// unrelated statement on billing -> calling SELECT status twice on orders
	// MUST keep recorded order NEW, PAID (both <32 and >=32 mocks, read & write).
	t.Run("cc2_blockerA_per_key_multi_db_unrelated_billing_preserves_order", func(t *testing.T) {
		for _, totalMocks := range []int{3, 40} {
			t.Run(fmt.Sprintf("n_%d", totalMocks), func(t *testing.T) {
				rq := "SELECT status FROM orders WHERE id = 7"
				wq := "INSERT INTO order_events (kind) VALUES ('created')"
				mocks := []*models.Mock{
					mkTestMySQLQueryMock(t, "ba-r1", rq, "NEW", base.Add(1*time.Second), map[string]string{"databaseUnknown": "true"}, nil),
					mkTestMySQLQueryMock(t, "ba-r2", rq, "PAID", base.Add(2*time.Second), map[string]string{"database": "orders"}, nil),
					mkTestMySQLQueryMock(t, "ba-w1", wq, "W-1", base.Add(3*time.Second), map[string]string{"databaseUnknown": "true"}, nil),
					mkTestMySQLQueryMock(t, "ba-w2", wq, "W-2", base.Add(4*time.Second), map[string]string{"database": "orders"}, nil),
					mkTestMySQLQueryMock(t, "ba-other-db", "SELECT balance FROM billing_ledger WHERE id = 1", "bill-ok", base.Add(5*time.Second), map[string]string{"database": "billing"}, nil),
				}
				for i := len(mocks); i < totalMocks; i++ {
					mocks = append(mocks, mkTestMySQLQueryMock(t, fmt.Sprintf("ba-pad-%d", i), fmt.Sprintf("SELECT %d", i), "pad", base.Add(time.Duration(10+i)*time.Second), map[string]string{"database": "billing"}, nil))
				}
				mm := makeExactTestMySQLManager(t, fmt.Sprintf("cc2-ba-%d", totalMocks), mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
				ordCtx := &wire.DecodeContext{Database: "orders"}
				r1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(rq), mm, ordCtx)
				r2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(rq), mm, ordCtx)
				if !ok1 || okInfo(r1) != "NEW" || !ok2 || okInfo(r2) != "PAID" {
					t.Fatalf("n=%d read [unknown,orders]+billing: got (%q,%v), (%q,%v); want NEW, PAID", totalMocks, okInfo(r1), ok1, okInfo(r2), ok2)
				}
				w1, wok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mm, ordCtx)
				w2, wok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mm, ordCtx)
				if !wok1 || okInfo(w1) != "W-1" || !wok2 || okInfo(w2) != "W-2" {
					t.Fatalf("n=%d write [unknown,orders]+billing: got (%q,%v), (%q,%v); want W-1, W-2", totalMocks, okInfo(w1), wok1, okInfo(w2), wok2)
				}
			})
		}
	})

	// cc2 Fix-Along C: int8 (bool), int16, and uint64 live params against
	// YAML-reloaded int recorded params in reverse order (>=32 mocks).
	t.Run("cc2_fixalongC_int8_int16_uint64_reverse_order", func(t *testing.T) {
		const sql = "SELECT v FROM flags WHERE active = ? AND ver = ? AND uid = ? AND day = ?"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			day := fmt.Sprintf("2026-12-%02d", (i%28)+1)
			if i >= 28 {
				day = fmt.Sprintf("2026-11-%02d", (i-28)+1)
			}
			m := mkTestMySQLExecMock(t, fmt.Sprintf("cc2-fc-%02d", i), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeTiny), Value: int(1)},
				{Type: uint16(mysql.FieldTypeShort), Value: int(42)},
				{Type: uint16(mysql.FieldTypeLongLong), Unsigned: true, Value: int(9001)},
				{Type: uint16(mysql.FieldTypeString), Value: day},
			}, "fc-"+day, base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "cc2-fc", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 4}},
		}
		// Warm ownIdx with 1 drifted day, then call day 05 before day 02 using int8/int16/uint64.
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeTiny), Value: int8(1)},
			{Type: uint16(mysql.FieldTypeShort), Value: int16(42)},
			{Type: uint16(mysql.FieldTypeLongLong), Unsigned: true, Value: uint64(9001)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-10-15"},
		}), mm, dctx)
		r5, ok5, miss5, err5 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeTiny), Value: int8(1)},
			{Type: uint16(mysql.FieldTypeShort), Value: int16(42)},
			{Type: uint16(mysql.FieldTypeLongLong), Unsigned: true, Value: uint64(9001)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-05"},
		}), mm, dctx)
		if err5 != nil || !ok5 || okInfo(r5) != "fc-2026-12-05" {
			t.Fatalf("int8/int16/uint64 day 05 = (%q, %v, %v, miss=%s), want fc-2026-12-05", okInfo(r5), ok5, err5, miss5)
		}
	})

	// Point 37: SQL function/EXTRACT expressions hand over real unit hints
	// ("month", "hour", "weekday") to dynamicval.
	t.Run("point37_extract_and_calendar_func_field_hints", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sql  string
			want string
		}{
			{"month_func", "SELECT * FROM orders WHERE MONTH(created_at) = 12", "month"},
			{"hour_func", "SELECT * FROM logs WHERE HOUR(ts) = 14", "hour"},
			{"weekday_func", "SELECT * FROM shifts WHERE WEEKDAY(started_at) = 4", "weekday"},
			{"extract_hour", "SELECT * FROM metrics WHERE EXTRACT(HOUR FROM ts) = 14", "hour"},
			{"between_month", "SELECT * FROM reports WHERE MONTH(created_at) BETWEEN 11 AND 12", "month"},
		} {
			got := replayer.ExtractSQLLitColsForTest(tc.sql)
			if len(got) == 0 || got[0] != tc.want {
				t.Errorf("%s (%q): got litCols=%v, want first=%q", tc.name, tc.sql, got, tc.want)
			}
		}
	})

	// cc2 O(N^2) blocker regression: 2,000 distinct exact calls when recorded
	// database is absent (pre-v3.7.25 recordings) or when CI replays under
	// another login must build st.authByRecKey in one pass (O(N), not O(N^2)).
	t.Run("cc2_exact_2000_unknown_db_and_other_login_linear", func(t *testing.T) {
		const n = 2000
		for _, tc := range []struct {
			name    string
			recMeta map[string]string
			liveCtx *wire.DecodeContext
		}{
			{
				name:    "pre_v3725_missing_recorded_db",
				recMeta: map[string]string{},
				liveCtx: &wire.DecodeContext{Database: "shop"},
			},
			{
				name:    "ci_other_login_user",
				recMeta: map[string]string{"database": "shop", "username": "app_user"},
				liveCtx: &wire.DecodeContext{Database: "shop", Username: "ci_runner"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, 0, n)
				queries := make([]string, 0, n)
				for i := 0; i < n; i++ {
					q := fmt.Sprintf("SELECT name FROM items WHERE id = %d", i+1)
					queries = append(queries, q)
					meta := make(map[string]string, len(tc.recMeta))
					for k, v := range tc.recMeta {
						meta[k] = v
					}
					mocks = append(mocks, mkTestMySQLQueryMock(t, fmt.Sprintf("lin-%s-%d", tc.name, i), q, fmt.Sprintf("item-%d", i+1), base.Add(time.Duration(i)*time.Microsecond), meta, nil))
				}
				mm := makeExactTestMySQLManager(t, "lin-"+tc.name, mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
				start := time.Now()
				for i, q := range queries {
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, tc.liveCtx)
					if err != nil || !ok || okInfo(resp) != fmt.Sprintf("item-%d", i+1) {
						t.Fatalf("call %d failed: ok=%v info=%q err=%v miss=%s", i, ok, okInfo(resp), err, miss)
					}
				}
				if elapsed := time.Since(start); elapsed > 2*time.Second {
					t.Fatalf("%s 2,000 exact calls took %v (>2s, O(N^2) regression)", tc.name, elapsed)
				}
			})
		}
	})
}

// TestMySQLFinalReview_Point43_44_AndFlywayLiquibaseStartup verifies:
//   - INBOX 10:38: Flyway (flyway_schema_history execution_time 12 -> 47) and
//     Liquibase (DATABASECHANGELOG) inserts before the first test, through
//     decode and the real MockManager store (ServeExactPool), are served with
//     ONE Info notice whatever the judge says.
//   - Point 43: EVERY scalar leaf reaches the judge (DOUBLE, FLOAT, DECIMAL,
//     INT vs DOUBLE, JSON 12 vs 12.5 and "12" vs 12.5, mixed raw SQL literals),
//     never refused on a parser-side type switch.
//   - Point 44: A loaned answer (startup/background/other-test) is whole:
//     responses carrying SERVER_STATUS_CURSOR_EXISTS (0x0040) or
//     SERVER_MORE_RESULTS_EXISTS (0x0008), or COM_STMT_FETCH, are never lent.
func TestMySQLFinalReview_Point43_44_AndFlywayLiquibaseStartup(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	// 1. Flyway history insert (execution_time 12 -> 47) and Liquibase
	//    DATABASECHANGELOG insert BEFORE the first test (outside-test view on
	//    real MockManager via ServeExactPool): BOTH served with ONE Info notice.
	t.Run("flyway_and_liquibase_startup_before_first_test", func(t *testing.T) {
		flywayRec := "INSERT INTO flyway_schema_history (installed_rank, version, description, type, script, checksum, installed_by, installed_on, execution_time, success) VALUES (1, '1', 'init', 'SQL', 'V1__init.sql', 123456, 'root', '2026-12-24 10:00:00', 12, 1)"
		flywayLive := "INSERT INTO flyway_schema_history (installed_rank, version, description, type, script, checksum, installed_by, installed_on, execution_time, success) VALUES (1, '1', 'init', 'SQL', 'V1__init.sql', 123456, 'root', '2026-12-25 10:00:00', 47, 1)"
		liquiRec := "INSERT INTO DATABASECHANGELOG (ID, AUTHOR, FILENAME, DATEEXECUTED, ORDEREXECUTED, EXECTYPE, MD5SUM, DESCRIPTION, COMMENTS, TAG, LIQUIBASE, CONTEXTS, LABELS, DEPLOYMENT_ID) VALUES ('1', 'dev', 'db/changelog.xml', '2026-12-24 10:00:00', 1, 'EXECUTED', '9:abc123', 'createTable', '', NULL, '4.29.0', NULL, NULL, '6655480012')"
		liquiLive := "INSERT INTO DATABASECHANGELOG (ID, AUTHOR, FILENAME, DATEEXECUTED, ORDEREXECUTED, EXECTYPE, MD5SUM, DESCRIPTION, COMMENTS, TAG, LIQUIBASE, CONTEXTS, LABELS, DEPLOYMENT_ID) VALUES ('1', 'dev', 'db/changelog.xml', '2026-12-25 10:00:00', 1, 'EXECUTED', '9:abc123', 'createTable', '', NULL, '4.29.0', NULL, NULL, '6664120045')"

		mFly := mkTestMySQLQueryMock(t, "startup-flyway", flywayRec, "flyway-ok", base.Add(-20*time.Second), map[string]string{"type": "mocks", "database": "app"}, nil)
		mFly.TestModeInfo.Lifetime = models.LifetimeSession
		mLiq := mkTestMySQLQueryMock(t, "startup-liquibase", liquiRec, "liquibase-ok", base.Add(-19*time.Second), map[string]string{"type": "mocks", "database": "app"}, nil)
		mLiq.TestModeInfo.Lifetime = models.LifetimeSession

		// Also verify COM_STMT_EXECUTE Flyway insert (execution_time 12 -> 47) before first test.
		const flyExecSQL = "INSERT INTO flyway_schema_history (installed_rank, version, description, execution_time, success) VALUES (?, ?, ?, ?, ?)"
		mFlyPrep := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "startup-flyway-prep",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "connection", "connID": "c1", "database": "app"},
				ReqTimestampMock: base.Add(-21 * time.Second),
				ResTimestampMock: base.Add(-21*time.Second + time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(1 + len(flyExecSQL)), SequenceID: 0}, Type: "COM_STMT_PREPARE"},
						Message: &mysql.StmtPreparePacket{Query: flyExecSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
						Message: &mysql.StmtPrepareOkPacket{Status: 0, StatementID: 7, NumColumns: 0, NumParams: 5},
					},
				}},
			},
		}
		mFlyPrep.TestModeInfo.Lifetime = models.LifetimeConnection
		mFlyExec := mkTestMySQLExecMock(t, "startup-flyway-exec", flyExecSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "1"},
			{Type: uint16(mysql.FieldTypeString), Value: "init"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(12)},
			{Type: uint16(mysql.FieldTypeTiny), Value: int8(1)},
		}, "flyway-exec-ok", base.Add(-18*time.Second), nil)
		mFlyExec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 7
		mFlyExec.Spec.Metadata["database"] = "app"
		mFlyExec.TestModeInfo.Lifetime = models.LifetimeSession

		core, logs := observer.New(zap.InfoLevel)
		obsLogger := zap.New(core)
		mm := proxy.NewMockManager(nil, nil, obsLogger)
		defer mm.Close()
		sessionMocks := []*models.Mock{mFly, mLiq, mFlyPrep, mFlyExec}
		mm.SetMocksWithWindow(nil, sessionMocks, models.BaseTime, time.Now().Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mFly.Name, mLiq.Name, mFlyPrep.Name, mFlyExec.Name})

		dctx := &wire.DecodeContext{
			Database:           "app",
			StmtIDToQuery:      map[uint32]string{7: flyExecSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 5}},
		}

		rFly, okFly, missFly, errFly := replayer.MatchForTest(ctx, obsLogger, liveQueryReq(flywayLive), mm, dctx)
		if errFly != nil || !okFly || okInfo(rFly) != "flyway-ok" {
			t.Fatalf("startup Flyway COM_QUERY refused: ok=%v info=%q err=%v miss=%s", okFly, okInfo(rFly), errFly, missFly)
		}
		rLiq, okLiq, missLiq, errLiq := replayer.MatchForTest(ctx, obsLogger, liveQueryReq(liquiLive), mm, dctx)
		if errLiq != nil || !okLiq || okInfo(rLiq) != "liquibase-ok" {
			t.Fatalf("startup Liquibase COM_QUERY refused: ok=%v info=%q err=%v miss=%s", okLiq, okInfo(rLiq), errLiq, missLiq)
		}
		rFlyEx, okFlyEx, missFlyEx, errFlyEx := replayer.MatchForTest(ctx, obsLogger, liveExecReq(7, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "1"},
			{Type: uint16(mysql.FieldTypeString), Value: "init"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(47)},
			{Type: uint16(mysql.FieldTypeTiny), Value: int8(1)},
		}), mm, dctx)
		if errFlyEx != nil || !okFlyEx || okInfo(rFlyEx) != "flyway-exec-ok" {
			t.Fatalf("startup Flyway COM_STMT_EXECUTE refused: ok=%v info=%q err=%v miss=%s", okFlyEx, okInfo(rFlyEx), errFlyEx, missFlyEx)
		}
		infoNotices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "outside every test") {
				infoNotices++
			}
		}
		if infoNotices != 1 {
			t.Fatalf("startup outside-test Info notices = %d, want exactly 1", infoNotices)
		}
	})

	// 2. Point 43: EVERY scalar leaf reaches the judge (DOUBLE, INT vs DOUBLE,
	//    DECIMAL string vs DOUBLE, JSON int vs float, and JSON string vs number).
	t.Run("point43_every_scalar_leaf_reaches_judge", func(t *testing.T) {
		const sqlTS = "INSERT INTO metrics (created_at, payload) VALUES (?, ?)"
		mRec := mkTestMySQLExecMock(t, "p43-ts-1", sqlTS, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(1766554800.5)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"created_at":1766554800,"event_ms":"1766554800123"}`},
		}, "p43-ok-1", base.Add(1*time.Second), nil)
		mRec.Spec.Metadata["database"] = "shop"

		mDec := mkTestMySQLExecMock(t, "p43-ts-2", sqlTS, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeNewDecimal), Value: "1766554800.50"},
			{Type: uint16(mysql.FieldTypeString), Value: `{"created_at":1766554800,"event_ms":1766554800123}`},
		}, "p43-ok-2", base.Add(2*time.Second), nil)
		mDec.Spec.Metadata["database"] = "shop"

		mm := makeExactTestMySQLManager(t, "p43-test", []*models.Mock{mRec, mDec}, nil, []*models.Mock{mRec, mDec}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sqlTS},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
		}

		// Live 1: INT64 vs recorded DOUBLE, JSON float vs int, and JSON number vs string.
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1766641200)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"created_at":1766641200.5,"event_ms":1766641200456}`},
		}), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "p43-ok-1" {
			t.Fatalf("Point 43 INT vs DOUBLE + JSON mixed-type leaf failed: ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}

		// Live 2: DOUBLE vs recorded DECIMAL string, and JSON string vs number.
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(1766641200.25)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"created_at":"1766641200.5","event_ms":"1766641200456"}`},
		}), mm, dctx)
		if err2 != nil || !ok2 || okInfo(r2) != "p43-ok-2" {
			t.Fatalf("Point 43 DOUBLE vs DECIMAL string leaf failed: ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
		}

		// Negative guard: business column price (12 vs 12.5) reaches the judge and stays REFUSED.
		const sqlPrice = "INSERT INTO items (price) VALUES (?)"
		mPrice := mkTestMySQLExecMock(t, "p43-price", sqlPrice, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(12)},
		}, "price-ok", base.Add(3*time.Second), nil)
		mPrice.Spec.Metadata["database"] = "shop"
		mmPrice := makeExactTestMySQLManager(t, "p43-price-test", []*models.Mock{mPrice}, nil, []*models.Mock{mPrice}, winStart, winEnd, base.Add(time.Minute))
		dctxPrice := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{2: sqlPrice},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{2: {StatementID: 2, NumParams: 1}},
		}
		if _, okP, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(12.5)},
		}), mmPrice, dctxPrice); okP {
			t.Fatal("Point 43 negative: business price 12 vs 12.5 must stay refused by judge")
		}
	})

	// 3. Point 44: A loaned answer (startup/background/other-test) is whole:
	//    responses carrying SERVER_STATUS_CURSOR_EXISTS (0x0040) or
	//    SERVER_MORE_RESULTS_EXISTS (0x0008) are never lent to an open test.
	t.Run("point44_no_incomplete_cursor_or_more_results_lent", func(t *testing.T) {
		q := "SELECT id FROM cursor_table WHERE tenant = 'acme'"
		mCursor := mkTestMySQLQueryMock(t, "lent-cursor", q, "cursor-partial", base.Add(-10*time.Second), map[string]string{"type": "config", "database": "shop"}, nil)
		mCursor.Spec.MySQLResponses[0].Message = &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0042, Info: "cursor-partial"}
		mCursor.TestModeInfo.Lifetime = models.LifetimeSession

		mMore := mkTestMySQLQueryMock(t, "lent-more", q, "more-partial", base.Add(-9*time.Second), map[string]string{"type": "config", "database": "shop"}, nil)
		mMore.Spec.MySQLResponses[0].Message = &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x000a, Info: "more-partial"}
		mMore.TestModeInfo.Lifetime = models.LifetimeSession

		mWhole := mkTestMySQLQueryMock(t, "lent-whole", q, "whole-ok", base.Add(-8*time.Second), map[string]string{"type": "config", "database": "shop"}, nil)
		mWhole.Spec.MySQLResponses[0].Message = &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002, Info: "whole-ok"}
		mWhole.TestModeInfo.Lifetime = models.LifetimeSession

		// Open test owns no copy of q -> must skip both cursor/more mocks and lend ONLY mWhole!
		mOwnOther := mkTestMySQLQueryMock(t, "own-other", "SELECT 1", "one", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "p44-test", []*models.Mock{mOwnOther}, []*models.Mock{mCursor, mMore, mWhole}, []*models.Mock{mOwnOther}, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{Database: "shop"}

		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "whole-ok" {
			t.Fatalf("Point 44 lent query: got (%q, ok=%v, err=%v, miss=%s), want whole-ok (skipping cursor/more)", okInfo(resp), ok, err, miss)
		}

		// When ONLY cursor/more mocks exist in startup/background (including
		// BinaryProtocolResultSet EOFAfterColumns 0x0040 with FinalResponse==nil
		// and CLIENT_DEPRECATE_EOF len>=13 session-track terminator), never lend them.
		eofAfterCols := []byte{0x05, 0x00, 0x00, 0x02, 0xfe, 0x00, 0x00, 0x42, 0x00}
		mBinCursor := mkTestMySQLQueryMock(t, "lent-bin-cursor", q, "bin-cursor", base.Add(-7*time.Second), map[string]string{"type": "config", "database": "shop"}, nil)
		mBinCursor.Spec.MySQLResponses[0].Message = &mysql.BinaryProtocolResultSet{EOFAfterColumns: eofAfterCols}
		mBinCursor.TestModeInfo.Lifetime = models.LifetimeSession

		// CLIENT_DEPRECATE_EOF OK-replacing-EOF with 14-byte payload (>=13 bytes total) carrying 0x0008.
		okReplEOF := []byte{0x0e, 0x00, 0x00, 0x03, 0xfe, 0x00, 0x00, 0x0a, 0x00, 0x00, 0x00, 0x06, 't', 'r', 'a', 'c', 'k', '!'}
		mDepEOFMore := mkTestMySQLQueryMock(t, "lent-depeof-more", q, "depeof-more", base.Add(-6*time.Second), map[string]string{"type": "config", "database": "shop"}, nil)
		mDepEOFMore.Spec.MySQLResponses[0].Message = &mysql.TextResultSet{FinalResponse: &mysql.GenericResponse{Data: okReplEOF, Type: "EOF"}}
		mDepEOFMore.TestModeInfo.Lifetime = models.LifetimeSession

		mmPartialOnly := makeExactTestMySQLManager(t, "p44-partial-only", []*models.Mock{mOwnOther}, []*models.Mock{mCursor, mMore, mBinCursor, mDepEOFMore}, []*models.Mock{mOwnOther}, winStart, winEnd, base.Add(time.Minute))
		if resp2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mmPartialOnly, dctx); ok2 {
			t.Fatalf("Point 44 partial-only must NOT lend cursor/more response, got %q", okInfo(resp2))
		}

		// Open test's OWN cursor recording IS still served (Point 44 applies only to loaned answers).
		mOwnCursor := mkTestMySQLQueryMock(t, "own-cursor", q, "own-cursor-ok", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mOwnCursor.Spec.MySQLResponses[0].Message = &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0042, Info: "own-cursor-ok"}
		mmOwn := makeExactTestMySQLManager(t, "p44-own-cursor", []*models.Mock{mOwnCursor}, nil, []*models.Mock{mOwnCursor}, winStart, winEnd, base.Add(time.Minute))
		if resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mmOwn, dctx); err3 != nil || !ok3 || okInfo(resp3) != "own-cursor-ok" {
			t.Fatalf("Point 44 open test's own cursor must still be served: ok=%v info=%q err=%v miss=%s", ok3, okInfo(resp3), err3, miss3)
		}
	})
}

func TestMySQLFinalReview_Walk_ReorderedWriteColsAndSignedLiterals(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	dctx := &wire.DecodeContext{Database: "shop"}

	// 1. Reordered UPDATE SET (inlined text): same values served, changed value refused,
	//    missing column refused, left-to-right self-referential SET refused, dynamic value served.
	t.Run("reordered_update_text", func(t *testing.T) {
		rec := "UPDATE users SET name='alice', city='paris' WHERE id=42"
		liveSame := "UPDATE users SET city='paris', name='alice' WHERE id=42"
		liveDiffVal := "UPDATE users SET city='paris', name='bob' WHERE id=42"
		liveDiffWhere := "UPDATE users SET city='paris', name='alice' WHERE id=43"
		liveMissingCol := "UPDATE users SET city='paris' WHERE id=42"

		m1 := mkTestMySQLQueryMock(t, "upd-reord-1", rec, "upd-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "upd-reord-pos", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSame), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "upd-ok" {
			t.Fatalf("reordered UPDATE text refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		// Second identical call (only 1 recorded write) MUST be refused (Point 14).
		if _, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSame), mm, dctx); ok2 {
			t.Fatal("second repeated reordered UPDATE write must be refused")
		}

		for _, tc := range []struct {
			name string
			live string
		}{
			{"changed_value", liveDiffVal},
			{"changed_where", liveDiffWhere},
			{"missing_col", liveMissingCol},
		} {
			mNeg := mkTestMySQLQueryMock(t, "upd-neg-"+tc.name, rec, "upd-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
			mmNeg := makeExactTestMySQLManager(t, "upd-neg-"+tc.name, []*models.Mock{mNeg}, nil, []*models.Mock{mNeg}, winStart, winEnd, base.Add(time.Minute))
			if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.live), mmNeg, dctx); okN {
				t.Fatalf("reordered UPDATE negative %s must be refused", tc.name)
			}
		}

		// Reordered UPDATE with dynamic UUID value under its column name -> served.
		recDyn := "UPDATE users SET name='alice', trace_id='550e8400-e29b-41d4-a716-446655440000' WHERE id=42"
		liveDyn := "UPDATE users SET trace_id='6ba7b810-9dad-11d1-80b4-00c04fd430c8', name='alice' WHERE id=42"
		mDyn := mkTestMySQLQueryMock(t, "upd-dyn", recDyn, "upd-dyn-ok", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmDyn := makeExactTestMySQLManager(t, "upd-dyn", []*models.Mock{mDyn}, nil, []*models.Mock{mDyn}, winStart, winEnd, base.Add(time.Minute))
		if respD, okD, missD, errD := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDyn), mmDyn, dctx); errD != nil || !okD || okInfo(respD) != "upd-dyn-ok" {
			t.Fatalf("reordered UPDATE with dynamic UUID refused: ok=%v info=%q err=%v miss=%s", okD, okInfo(respD), errD, missD)
		}

		// Left-to-right dependent SET (SET a=b, b=1 vs SET b=1, a=b) MUST stay refused.
		mDep := mkTestMySQLQueryMock(t, "upd-dep", "UPDATE t SET a = b, b = 1 WHERE id = 1", "dep-ok", base.Add(3*time.Second), map[string]string{"database": "shop"}, nil)
		mmDep := makeExactTestMySQLManager(t, "upd-dep", []*models.Mock{mDep}, nil, []*models.Mock{mDep}, winStart, winEnd, base.Add(time.Minute))
		if _, okDep, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE t SET b = 1, a = b WHERE id = 1"), mmDep, dctx); okDep {
			t.Fatal("self-referential left-to-right UPDATE SET must NOT be reordered")
		}
	})

	// 2. Reordered INSERT column list (single-row & multi-row inlined text).
	t.Run("reordered_insert_text", func(t *testing.T) {
		rec := "INSERT INTO users (email, name) VALUES ('a@b.com', 'alice'), ('c@d.com', 'bob')"
		liveSame := "INSERT INTO users (name, email) VALUES ('alice', 'a@b.com'), ('bob', 'c@d.com')"
		liveDiff := "INSERT INTO users (name, email) VALUES ('alice', 'a@b.com'), ('charlie', 'c@d.com')"

		m1 := mkTestMySQLQueryMock(t, "ins-reord-1", rec, "ins-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mm := makeExactTestMySQLManager(t, "ins-reord-pos", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSame), mm, dctx); err != nil || !ok || okInfo(resp) != "ins-ok" {
			t.Fatalf("reordered multi-row INSERT text refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		mNeg := mkTestMySQLQueryMock(t, "ins-reord-neg", rec, "ins-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mmNeg := makeExactTestMySQLManager(t, "ins-reord-neg", []*models.Mock{mNeg}, nil, []*models.Mock{mNeg}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDiff), mmNeg, dctx); okN {
			t.Fatal("reordered INSERT with one changed value must be refused")
		}
	})

	// 3. Reordered UPDATE & INSERT prepared statements (COM_STMT_PREPARE + COM_STMT_EXECUTE).
	t.Run("reordered_prepared_update_and_insert", func(t *testing.T) {
		mkPrep := func(name, sql string, stmtID uint32, numParams uint16) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "connection", "connID": "c1", "database": "shop"},
					ReqTimestampMock: base.Add(1 * time.Second),
					ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(1 + len(sql)), SequenceID: 0}, Type: "COM_STMT_PREPARE"},
							Message: &mysql.StmtPreparePacket{Query: sql},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
							Message: &mysql.StmtPrepareOkPacket{Status: 0, StatementID: stmtID, NumColumns: 0, NumParams: numParams},
						},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimeConnection
			return m
		}
		livePrep := func(sql string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(1 + len(sql)), SequenceID: 0}, Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: sql},
				},
			}
		}

		// Prepared UPDATE: recorded (name, city, id) vs live (city, name, id).
		recUpd := "UPDATE users SET name = ?, city = ? WHERE id = ?"
		liveUpd := "UPDATE users SET city = ?, name = ? WHERE id = ?"
		mPrep := mkPrep("prep-upd", recUpd, 11, 3)
		mExec := mkTestMySQLExecMock(t, "exec-upd", recUpd, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}, "prep-upd-ok", base.Add(2*time.Second), nil)
		mExec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 11
		mExec.Spec.Metadata["database"] = "shop"

		mm := makeExactTestMySQLManager(t, "prep-upd-pos", []*models.Mock{mPrep, mExec}, []*models.Mock{mPrep}, []*models.Mock{mPrep, mExec}, winStart, winEnd, base.Add(time.Minute))
		dctxPrep := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
		}
		if _, okP, missP, errP := replayer.MatchForTest(ctx, zap.NewNop(), livePrep(liveUpd), mm, dctxPrep); errP != nil || !okP {
			t.Fatalf("reordered prepared UPDATE PREPARE refused: ok=%v err=%v miss=%s", okP, errP, missP)
		}
		dctxPrep.StmtIDToQuery[11] = liveUpd
		dctxPrep.PreparedStatements[11] = &mysql.StmtPrepareOkPacket{StatementID: 11, NumParams: 3}

		respE, okE, missE, errE := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(11, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}), mm, dctxPrep)
		if errE != nil || !okE || okInfo(respE) != "prep-upd-ok" {
			t.Fatalf("reordered prepared UPDATE EXECUTE refused: ok=%v info=%q err=%v miss=%s", okE, okInfo(respE), errE, missE)
		}

		// Prepared UPDATE negative: swapped columns AND changed name ("bob") MUST be refused.
		mPrepN := mkPrep("prep-upd-n", recUpd, 11, 3)
		mExecN := mkTestMySQLExecMock(t, "exec-upd-n", recUpd, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}, "prep-upd-ok", base.Add(2*time.Second), nil)
		mExecN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 11
		mExecN.Spec.Metadata["database"] = "shop"
		mmN := makeExactTestMySQLManager(t, "prep-upd-neg", []*models.Mock{mPrepN, mExecN}, []*models.Mock{mPrepN}, []*models.Mock{mPrepN, mExecN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(11, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeString), Value: "bob"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}), mmN, dctxPrep); okN {
			t.Fatal("reordered prepared UPDATE with changed value must be refused")
		}

		// Prepared INSERT: recorded (email, name) vs live (name, email).
		recIns := "INSERT INTO users (email, name) VALUES (?, ?)"
		liveIns := "INSERT INTO users (name, email) VALUES (?, ?)"
		mPrepI := mkPrep("prep-ins", recIns, 12, 2)
		mExecI := mkTestMySQLExecMock(t, "exec-ins", recIns, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "a@b.com"},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
		}, "prep-ins-ok", base.Add(3*time.Second), nil)
		mExecI.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 12
		mExecI.Spec.Metadata["database"] = "shop"

		mmI := makeExactTestMySQLManager(t, "prep-ins-pos", []*models.Mock{mPrepI, mExecI}, []*models.Mock{mPrepI}, []*models.Mock{mPrepI, mExecI}, winStart, winEnd, base.Add(time.Minute))
		dctxIns := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{12: liveIns},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{12: {StatementID: 12, NumParams: 2}},
		}
		if _, okPI, missPI, errPI := replayer.MatchForTest(ctx, zap.NewNop(), livePrep(liveIns), mmI, dctxIns); errPI != nil || !okPI {
			t.Fatalf("reordered prepared INSERT PREPARE refused: ok=%v err=%v miss=%s", okPI, errPI, missPI)
		}
		respEI, okEI, missEI, errEI := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(12, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "a@b.com"},
		}), mmI, dctxIns)
		if errEI != nil || !okEI || okInfo(respEI) != "prep-ins-ok" {
			t.Fatalf("reordered prepared INSERT EXECUTE refused: ok=%v info=%q err=%v miss=%s", okEI, okInfo(respEI), errEI, missEI)
		}

		// Prepared INSERT negative: changed email must be refused.
		mPrepIN := mkPrep("prep-ins-n", recIns, 12, 2)
		mExecIN := mkTestMySQLExecMock(t, "exec-ins-n", recIns, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "a@b.com"},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
		}, "prep-ins-ok", base.Add(3*time.Second), nil)
		mExecIN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 12
		mExecIN.Spec.Metadata["database"] = "shop"
		mmIN := makeExactTestMySQLManager(t, "prep-ins-neg", []*models.Mock{mPrepIN, mExecIN}, []*models.Mock{mPrepIN}, []*models.Mock{mPrepIN, mExecIN}, winStart, winEnd, base.Add(time.Minute))
		if _, okIN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(12, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "other@b.com"},
		}), mmIN, dctxIns); okIN {
			t.Fatal("reordered prepared INSERT with changed value must be refused")
		}
	})

	// 4. Fix-along 1 (walk 9): unary leading minus in inlined numeric literals
	//    reaches dynamicval instead of failing on ?n vs -?n, while binary subtraction
	//    (a - 1 vs a + 1) and business sign flips (id = 1 vs id = -1) stay refused.
	t.Run("unary_minus_inlined_numeric_literal", func(t *testing.T) {
		recBig := "INSERT INTO events (id) VALUES (4123456789012345678)"
		liveNegBig := "INSERT INTO events (id) VALUES (-8123456789012345678)"
		// 1. With noise on body.query.literals.0, VALUES (4123...) vs VALUES (-8123...)
		//    matches the same template and serves cleanly.
		mMask := mkTestMySQLQueryMock(t, "signed-mask", recBig, "signed-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mMask.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mmMask := makeExactTestMySQLManager(t, "signed-mask", []*models.Mock{mMask}, nil, []*models.Mock{mMask}, winStart, winEnd, base.Add(time.Minute))
		if respS, okS, missS, errS := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveNegBig), mmMask, dctx); errS != nil || !okS || okInfo(respS) != "signed-ok" {
			t.Fatalf("unary minus inlined numeric literal failed to reach literal matcher: ok=%v info=%q err=%v miss=%s", okS, okInfo(respS), errS, missS)
		}

		// 2. Without noise, the diff reaches strictGate/dynamicval on body.query.literals.0
		//    (and template unary sign) instead of failing at matchQueryLive score=0.
		mNoNoise := mkTestMySQLQueryMock(t, "signed-nonoise", recBig, "signed-ok", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mmNoNoise := makeExactTestMySQLManager(t, "signed-nonoise", []*models.Mock{mNoNoise}, nil, []*models.Mock{mNoNoise}, winStart, winEnd, base.Add(time.Minute))
		if _, okNN, missNN, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveNegBig), mmNoNoise, dctx); !okNN {
			if !strings.Contains(missNN, "body.query.literals.0") {
				t.Fatalf("expected unary minus to reach literal diff body.query.literals.0, got miss=%s", missNN)
			}
		}

		// Business value sign flip (1 vs -1) MUST stay refused by dynamicval.
		mBiz := mkTestMySQLQueryMock(t, "signed-biz", "SELECT id FROM ledger WHERE amount = 1", "biz-ok", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmBiz := makeExactTestMySQLManager(t, "signed-biz", []*models.Mock{mBiz}, nil, []*models.Mock{mBiz}, winStart, winEnd, base.Add(time.Minute))
		if _, okB, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT id FROM ledger WHERE amount = -1"), mmBiz, dctx); okB {
			t.Fatal("business sign flip (amount = 1 vs -1) must stay refused")
		}

		// Binary subtraction (SELECT a - 1, SET value = value-1, WHERE x = ?-1)
		// MUST stay distinct from addition even with literal noise.
		for _, pair := range [][3]string{
			{"bin-sub", "SELECT a - 1 FROM ledger", "SELECT a + 1 FROM ledger"},
			{"bin-sub-value-col", "UPDATE counters SET value = value-1 WHERE id = 1", "UPDATE counters SET value = value+1 WHERE id = 1"},
			{"bin-sub-offset-col", "SELECT offset-1 FROM ledger", "SELECT offset+1 FROM ledger"},
			{"bin-sub-placeholder", "SELECT id FROM ledger WHERE x = ?-1", "SELECT id FROM ledger WHERE x = ?+1"},
		} {
			mSub := mkTestMySQLQueryMock(t, pair[0], pair[1], "sub-ok", base.Add(3*time.Second), map[string]string{"database": "shop"}, nil)
			mSub.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			mmSub := makeExactTestMySQLManager(t, pair[0], []*models.Mock{mSub}, nil, []*models.Mock{mSub}, winStart, winEnd, base.Add(time.Minute))
			if _, okSub, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(pair[2]), mmSub, dctx); okSub {
				t.Fatalf("%s: binary subtraction %q must NOT match %q", pair[0], pair[1], pair[2])
			}
		}
	})

	// 5. cc1 Blocker 1 + R1 Blockers 1-2: reordered upserts (ON DUPLICATE KEY
	//    UPDATE col=VALUES(col)), reordered counters (SET likes=likes+?, views=views+?),
	//    COM_QUERY string-vs-numeric type enforcement, and COM_STMT_EXECUTE wire Type enforcement.
	t.Run("reordered_upsert_counters_and_type_guards", func(t *testing.T) {
		// Text upsert: reordered columns + ON DUPLICATE KEY UPDATE col=VALUES(col).
		recUpsert := "INSERT INTO users (name, city) VALUES ('alice', 'paris') ON DUPLICATE KEY UPDATE name = VALUES(name), city = VALUES(city)"
		liveUpsertOK := "INSERT INTO users (city, name) VALUES ('paris', 'alice') ON DUPLICATE KEY UPDATE city = VALUES(city), name = VALUES(name)"
		liveUpsertDiff := "INSERT INTO users (city, name) VALUES ('paris', 'bob') ON DUPLICATE KEY UPDATE city = VALUES(city), name = VALUES(name)"

		mUp := mkTestMySQLQueryMock(t, "upsert-ok", recUpsert, "upsert-served", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mmUp := makeExactTestMySQLManager(t, "upsert-pos", []*models.Mock{mUp}, nil, []*models.Mock{mUp}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveUpsertOK), mmUp, dctx); err != nil || !ok || okInfo(resp) != "upsert-served" {
			t.Fatalf("reordered text upsert refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mUpN := mkTestMySQLQueryMock(t, "upsert-neg", recUpsert, "upsert-served", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mmUpN := makeExactTestMySQLManager(t, "upsert-neg", []*models.Mock{mUpN}, nil, []*models.Mock{mUpN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveUpsertDiff), mmUpN, dctx); okN {
			t.Fatal("reordered text upsert with changed value must be refused")
		}

		// Text counters: SET likes = likes + 1, views = views + 2 vs views first.
		recCnt := "UPDATE posts SET likes = likes + 1, views = views + 2 WHERE id = 9"
		liveCntOK := "UPDATE posts SET views = views + 2, likes = likes + 1 WHERE id = 9"
		liveCntDiff := "UPDATE posts SET views = views + 3, likes = likes + 1 WHERE id = 9"
		mCnt := mkTestMySQLQueryMock(t, "cnt-ok", recCnt, "cnt-served", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmCnt := makeExactTestMySQLManager(t, "cnt-pos", []*models.Mock{mCnt}, nil, []*models.Mock{mCnt}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveCntOK), mmCnt, dctx); err != nil || !ok || okInfo(resp) != "cnt-served" {
			t.Fatalf("reordered text counters refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mCntN := mkTestMySQLQueryMock(t, "cnt-neg", recCnt, "cnt-served", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmCntN := makeExactTestMySQLManager(t, "cnt-neg", []*models.Mock{mCntN}, nil, []*models.Mock{mCntN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveCntDiff), mmCntN, dctx); okN {
			t.Fatal("reordered text counters with changed increment must be refused")
		}

		// Prepared upsert + prepared counters (positive + negative).
		recUpPrep := "INSERT INTO users (name, city) VALUES (?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name), city = VALUES(city)"
		liveUpPrep := "INSERT INTO users (city, name) VALUES (?, ?) ON DUPLICATE KEY UPDATE city = VALUES(city), name = VALUES(name)"
		mUpExec := mkTestMySQLExecMock(t, "prep-upsert-exec", recUpPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
		}, "prep-upsert-ok", base.Add(3*time.Second), nil)
		mUpExec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mUpExec.Spec.Metadata["database"] = "shop"
		mmUpE := makeExactTestMySQLManager(t, "prep-upsert-pos", []*models.Mock{mUpExec}, nil, []*models.Mock{mUpExec}, winStart, winEnd, base.Add(time.Minute))
		dctxUp := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{21: liveUpPrep},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{21: {StatementID: 21, NumParams: 2}},
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(21, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
		}), mmUpE, dctxUp); err != nil || !ok || okInfo(resp) != "prep-upsert-ok" {
			t.Fatalf("reordered prepared upsert refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		recCntPrep := "UPDATE posts SET likes = likes + ?, views = views + ? WHERE id = ?"
		liveCntPrep := "UPDATE posts SET views = views + ?, likes = likes + ? WHERE id = ?"
		mCntExec := mkTestMySQLExecMock(t, "prep-cnt-exec", recCntPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "prep-cnt-ok", base.Add(4*time.Second), nil)
		mCntExec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 22
		mCntExec.Spec.Metadata["database"] = "shop"
		mmCntE := makeExactTestMySQLManager(t, "prep-cnt-pos", []*models.Mock{mCntExec}, nil, []*models.Mock{mCntExec}, winStart, winEnd, base.Add(time.Minute))
		dctxCnt := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{22: liveCntPrep},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{22: {StatementID: 22, NumParams: 3}},
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(22, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}), mmCntE, dctxCnt); err != nil || !ok || okInfo(resp) != "prep-cnt-ok" {
			t.Fatalf("reordered prepared counters refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// R1 Blocker 1 negative: wire Type mismatch (FieldTypeLong vs FieldTypeDouble)
		// with NewParamsBindFlag=1 MUST stay refused even on reordered writes.
		mTypeRec := mkTestMySQLExecMock(t, "type-guard-exec", recCntPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "prep-cnt-ok", base.Add(4*time.Second), nil)
		mTypeRec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 22
		mTypeRec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mTypeRec.Spec.Metadata["database"] = "shop"
		mmType := makeExactTestMySQLManager(t, "type-guard-neg", []*models.Mock{mTypeRec}, nil, []*models.Mock{mTypeRec}, winStart, winEnd, base.Add(time.Minute))
		reqDiffType := liveExecReq(22, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(2)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		})
		reqDiffType.Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		if _, okT, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqDiffType, mmType, dctxCnt); okT {
			t.Fatal("reordered prepared UPDATE with wire Type mismatch (Long vs Double) must be refused")
		}

		// R1 Blocker 2 negative: COM_QUERY string (?s) vs numeric (?n) literal mismatch
		// MUST stay refused even when ReqBodyNoise covers the literal position.
		mKind := mkTestMySQLQueryMock(t, "kind-guard", "UPDATE users SET code = 'abc', name = 'alice' WHERE id = 1", "kind-ok", base.Add(5*time.Second), map[string]string{"database": "shop"}, nil)
		mKind.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mmKind := makeExactTestMySQLManager(t, "kind-guard-neg", []*models.Mock{mKind}, nil, []*models.Mock{mKind}, winStart, winEnd, base.Add(time.Minute))
		if _, okK, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE users SET name = 'alice', code = 123 WHERE id = 1"), mmKind, dctx); okK {
			t.Fatal("reordered COM_QUERY string-vs-numeric literal mismatch must be refused even under ReqBodyNoise")
		}

		// Prepared upsert + prepared counters negative rows (1 changed value refused).
		mUpExecNeg := mkTestMySQLExecMock(t, "prep-upsert-neg", recUpPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
		}, "prep-upsert-ok", base.Add(3*time.Second), nil)
		mUpExecNeg.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mUpExecNeg.Spec.Metadata["database"] = "shop"
		mmUpEN := makeExactTestMySQLManager(t, "prep-upsert-neg", []*models.Mock{mUpExecNeg}, nil, []*models.Mock{mUpExecNeg}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(21, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeString), Value: "bob"},
		}), mmUpEN, dctxUp); okN {
			t.Fatal("reordered prepared upsert with changed value must be refused")
		}

		mCntExecNeg := mkTestMySQLExecMock(t, "prep-cnt-neg", recCntPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "prep-cnt-ok", base.Add(4*time.Second), nil)
		mCntExecNeg.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 22
		mCntExecNeg.Spec.Metadata["database"] = "shop"
		mmCntEN := makeExactTestMySQLManager(t, "prep-cnt-neg", []*models.Mock{mCntExecNeg}, nil, []*models.Mock{mCntExecNeg}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(22, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}), mmCntEN, dctxCnt); okN {
			t.Fatal("reordered prepared counters with changed increment must be refused")
		}

		// Unsigned flag mismatch with NewParamsBindFlag=1 MUST be refused.
		mUnsRec := mkTestMySQLExecMock(t, "uns-guard", recCntPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Unsigned: false, Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Unsigned: false, Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Unsigned: false, Value: int32(9)},
		}, "uns-ok", base.Add(4*time.Second), nil)
		mUnsRec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 22
		mUnsRec.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mUnsRec.Spec.Metadata["database"] = "shop"
		mmUns := makeExactTestMySQLManager(t, "uns-guard", []*models.Mock{mUnsRec}, nil, []*models.Mock{mUnsRec}, winStart, winEnd, base.Add(time.Minute))
		reqUns := liveExecReq(22, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Unsigned: true, Value: int32(2)},
			{Type: uint16(mysql.FieldTypeLong), Unsigned: false, Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Unsigned: false, Value: int32(9)},
		})
		reqUns.Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		if _, okU, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqUns, mmUns, dctxCnt); okU {
			t.Fatal("reordered prepared UPDATE with Unsigned flag mismatch must be refused")
		}

		// NULL vs non-NULL under ReqBodyNoise MUST stay refused.
		mNullN := mkTestMySQLExecMock(t, "null-noise-guard", recUpPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
		}, "null-ok", base.Add(5*time.Second), nil)
		mNullN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mNullN.Spec.Metadata["database"] = "shop"
		mNullN.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		mmNull := makeExactTestMySQLManager(t, "null-noise-guard", []*models.Mock{mNullN}, nil, []*models.Mock{mNullN}, winStart, winEnd, base.Add(time.Minute))
		if _, okNull, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(21, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeNULL), Value: nil},
		}), mmNull, dctxUp); okNull {
			t.Fatal("reordered prepared write with NULL vs non-NULL under ReqBodyNoise must be refused")
		}

		// Masked []byte parameter: non-empty []byte served, empty []byte refused.
		mMaskBin := mkTestMySQLExecMock(t, "mask-bin-ok", recUpPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("MASKED_SECRET_BYTES")},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
		}, "mask-bin-served", base.Add(5*time.Second), nil)
		mMaskBin.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mMaskBin.Spec.Metadata["database"] = "shop"
		mMaskBin.Noise = []string{"MASKED_SECRET_BYTES"}
		mmMB := makeExactTestMySQLManager(t, "mask-bin-pos", []*models.Mock{mMaskBin}, nil, []*models.Mock{mMaskBin}, winStart, winEnd, base.Add(time.Minute))
		if resp, okMB, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(21, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("live-binary-token")},
		}), mmMB, dctxUp); err != nil || !okMB || okInfo(resp) != "mask-bin-served" {
			t.Fatalf("reordered prepared write with masked []byte refused: ok=%v info=%q err=%v miss=%s", okMB, okInfo(resp), err, miss)
		}
		mMaskBinN := mkTestMySQLExecMock(t, "mask-bin-neg", recUpPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("MASKED_SECRET_BYTES")},
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
		}, "mask-bin-served", base.Add(5*time.Second), nil)
		mMaskBinN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mMaskBinN.Spec.Metadata["database"] = "shop"
		mMaskBinN.Noise = []string{"MASKED_SECRET_BYTES"}
		mmMBN := makeExactTestMySQLManager(t, "mask-bin-neg", []*models.Mock{mMaskBinN}, nil, []*models.Mock{mMaskBinN}, winStart, winEnd, base.Add(time.Minute))
		if _, okMBN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(21, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte{}},
		}), mmMBN, dctxUp); okMBN {
			t.Fatal("reordered prepared write with masked []byte vs empty []byte must be refused")
		}

		// R1 Blocker 2 (!checkTypes int64 vs string mismatch MUST be refused).
		mNoBind := mkTestMySQLExecMock(t, "nobind-kind-guard", recUpPrep, []mysql.Parameter{
			{Value: int64(1700000000)},
			{Value: "paris"},
		}, "nobind-ok", base.Add(6*time.Second), nil)
		mNoBind.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 21
		mNoBind.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 0
		mNoBind.Spec.Metadata["database"] = "shop"
		mmNB := makeExactTestMySQLManager(t, "nobind-kind-guard", []*models.Mock{mNoBind}, nil, []*models.Mock{mNoBind}, winStart, winEnd, base.Add(time.Minute))
		reqNB := liveExecReq(21, []mysql.Parameter{
			{Value: "paris"},
			{Value: "1700000001"},
		})
		reqNB.Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 0
		if _, okNB, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqNB, mmNB, dctxUp); okNB {
			t.Fatal("reordered COM_STMT_EXECUTE with !checkTypes int64 vs string must be refused")
		}

		// R1 Blocker 3: qualified/unqualified duplicate or multi-table cross-column SET MUST be refused.
		for _, pair := range [][3]string{
			{"qual-dup", "UPDATE t SET t.a = 1, a = 2 WHERE id = 1", "UPDATE t SET a = 2, t.a = 1 WHERE id = 1"},
			{"multi-table-dep", "UPDATE t1 JOIN t2 ON t1.id = t2.id SET t1.a = t2.a, t2.a = 1 WHERE t1.id = 1", "UPDATE t1 JOIN t2 ON t1.id = t2.id SET t2.a = 1, t1.a = t2.a WHERE t1.id = 1"},
		} {
			mDep := mkTestMySQLQueryMock(t, pair[0], pair[1], "dep-ok", base.Add(6*time.Second), map[string]string{"database": "shop"}, nil)
			mmDep := makeExactTestMySQLManager(t, pair[0], []*models.Mock{mDep}, nil, []*models.Mock{mDep}, winStart, winEnd, base.Add(time.Minute))
			if _, okDep, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(pair[2]), mmDep, dctx); okDep {
				t.Fatalf("%s: dependent UPDATE SET %q must NOT match %q", pair[0], pair[1], pair[2])
			}
		}

		// Different optimizer hint MUST stay refused on reordered writes.
		mHint := mkTestMySQLQueryMock(t, "hint-guard", "UPDATE /*+ MAX_EXECUTION_TIME(1000) */ users SET a = 'x', b = 'y' WHERE id = 1", "hint-ok", base.Add(6*time.Second), map[string]string{"database": "shop"}, nil)
		mmHint := makeExactTestMySQLManager(t, "hint-guard", []*models.Mock{mHint}, nil, []*models.Mock{mHint}, winStart, winEnd, base.Add(time.Minute))
		if _, okH, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE /*+ MAX_EXECUTION_TIME(5000) */ users SET b = 'y', a = 'x' WHERE id = 1"), mmHint, dctx); okH {
			t.Fatal("reordered UPDATE with different optimizer hint must be refused")
		}

		// R1 Blocker 1: user globalNoise.requestBody (body.-stripped keys from
		// query.go:requestBodyNoise) wildcard honors drift, while regex-guarded
		// globalNoise does NOT wildcard even if ReqBodyNoise is set.
		mUN := mkTestMySQLQueryMock(t, "user-noise-wild", "UPDATE users SET a = 'old_val', b = 'same' WHERE id = 1", "un-ok", base.Add(7*time.Second), map[string]string{"database": "shop"}, nil)
		mmUN := makeExactTestMySQLManager(t, "user-noise-wild", []*models.Mock{mUN}, nil, []*models.Mock{mUN}, winStart, winEnd, base.Add(time.Minute))
		if resp, okUN, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE users SET b = 'same', a = 'new_val' WHERE id = 1"), mmUN, dctx, nil, map[string][]string{"query.literals.0": {}}); err != nil || !okUN || okInfo(resp) != "un-ok" {
			t.Fatalf("user globalNoise.requestBody wildcard on reordered write refused: ok=%v info=%q err=%v miss=%s", okUN, okInfo(resp), err, miss)
		}
		mUNR := mkTestMySQLQueryMock(t, "user-noise-regex", "UPDATE users SET a = 'old_val', b = 'same' WHERE id = 1", "unr-ok", base.Add(7*time.Second), map[string]string{"database": "shop"}, nil)
		mUNR.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mmUNR := makeExactTestMySQLManager(t, "user-noise-regex", []*models.Mock{mUNR}, nil, []*models.Mock{mUNR}, winStart, winEnd, base.Add(time.Minute))
		if _, okUNR, _, _ := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE users SET b = 'same', a = 'completely_other' WHERE id = 1"), mmUNR, dctx, nil, map[string][]string{"query.literals.0": {"^old_"}}); okUNR {
			t.Fatal("regex-guarded user globalNoise.requestBody must NOT wildcard reordered write even over ReqBodyNoise")
		}
	})
}
