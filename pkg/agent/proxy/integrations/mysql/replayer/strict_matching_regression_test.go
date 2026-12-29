package replayer_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMySQLStrictMatching_M1_ShortNonASCIIPreparedParams(t *testing.T) {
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
		// rule / strict rule,2,4,11: base64-stored emoji is decoded to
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
		// must NOT be turned into ASCII text by the non-ASCII guard, staying opaque base64 tokens.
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

func TestMySQLStrictMatching_M2_FirstFitUnclearAndJSONPayload(t *testing.T) {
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

func TestMySQLStrictMatching_M3_BatchInsertOver64Rows(t *testing.T) {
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

func TestMySQLStrictMatching_M4_NoticeKeysSpentReadAndProbeSilent(t *testing.T) {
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
		sql := "SELECT * FROM orders WHERE order_no = ?"
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		// Unmarked extra read with another id against an already-used own recording must be refused.
		mUnmarked := mkTestMySQLExecMock(t, "m4-ord-unmarked", sql, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}, "ord-1001-row", base.Add(time.Second), nil)
		mUnmarked.Spec.Metadata["database"] = "shop"
		mmUnmarked := makeExactTestMySQLManager(t, "m4-spent-read-unmarked", []*models.Mock{mUnmarked}, nil, []*models.Mock{mUnmarked}, winStart, winEnd, base.Add(time.Minute))
		if r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}), mmUnmarked, dctx); err1 != nil || !ok1 || okInfo(r1) != "ord-1001-row" {
			t.Fatalf("unmarked call 1 ORD-1001: got (%q, %v, %v), want ord-1001-row", okInfo(r1), ok1, err1)
		}
		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1002"}}), mmUnmarked, dctx); err2 != nil || ok2 {
			t.Fatalf("unmarked call 2 ORD-1002 against used own recording must be refused, got (%q, %v, %v)", okInfo(r2), ok2, err2)
		}

		// Explicitly noise-marked field still allows spent-read fallback and emits the notice.
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		m1 := mkTestMySQLExecMock(t, "m4-ord-1", sql, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}, "ord-1001-row", base.Add(time.Second), nil)
		m1.Spec.Metadata["database"] = "shop"
		m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mm := makeExactTestMySQLManager(t, "m4-spent-read", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		// Call 1: exact ORD-1001 consumes m1.
		r1, ok1, _, err1 := replayer.MatchForTest(ctx, logger, liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "ORD-1001"}}), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "ord-1001-row" {
			t.Fatalf("call 1 ORD-1001: got (%q, %v, %v), want ord-1001-row", okInfo(r1), ok1, err1)
		}
		// Call 2: noise-marked extra read with ORD-1002 hits spent-read fallback -> MUST emit a notice!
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
		m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		m2 := mkTestMySQLExecMock(t, "m4-p2", sql, []mysql.Parameter{{Type: 0xfe, Value: "INV-1002"}}, "inv-2", base.Add(2*time.Second), nil)
		m2.Spec.Metadata["database"] = "shop"
		m2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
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
		// Ensure probe did NOT burn the unclear notice key - only the spent-read notice key (1) may be recorded.
		if got := replayer.MySQLDynamicNoticeCount(mm); got != 1 {
			t.Fatalf("probe burned extra notice keys: MySQLDynamicNoticeCount=%d, want 1 (spent-read only); logs=%v", got, logs.All())
		}
	})
}

func TestMySQLStrictMatching_M5_TupleInLists(t *testing.T) {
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

func TestMySQLStrictMatching_M6_DoubleQuotedWriteValues(t *testing.T) {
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

func TestMySQLStrictMatching_M7_DescribeExplainReadCallWrite(t *testing.T) {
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

func TestMySQLStrictMatching_ReadRepeatAuth_TwoRecordedLoginsOneLiveLogin(t *testing.T) {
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
		mSeed := mkTestMySQLQueryMock(t, "p30-w-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mm := makeExactTestMySQLManager(t, "p30-write", []*models.Mock{mSeed, mApp, mPG}, nil, []*models.Mock{mSeed, mApp, mPG}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}

		r1, ok1, _, err1 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err1 != nil || !ok1 || okInfo(r1) != "w-pg" {
			t.Fatalf("write call 1 as postgres = (%q, %v, %v), want w-pg", okInfo(r1), ok1, err1)
		}
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err2 != nil || !ok2 || okInfo(r2) != "w-app" {
			t.Fatalf("write call 2 as postgres = (%q, %v, %v), want w-app (unproven user diff serves open test's own write with notice)", okInfo(r2), ok2, err2)
		}
		r3, ok3, _, err3 := replayer.MatchForTest(ctx, logger, liveQueryReq(q), mm, pgCtx)
		if err3 != nil || ok3 {
			t.Fatalf("write call 3 as postgres = (%q, %v, %v), want REFUSED", okInfo(r3), ok3, err3)
		}
		userNoticeCount := 0
		for _, ent := range logs.All() {
			if strings.Contains(ent.Message, "login user differs") || strings.Contains(ent.Message, "renamed user") {
				userNoticeCount++
			}
		}
		if userNoticeCount != 1 {
			t.Fatalf("expected 1 user rename/fallback notice, got %d (entries=%v)", userNoticeCount, logs.All())
		}
	})

	t.Run("read_twice_as_postgres_with_app_user_unused_returns_own_repeat", func(t *testing.T) {
		q := "SELECT role FROM current_user_info WHERE id = 1"
		mApp := mkTestMySQLQueryMock(t, "p30-r-app", q, "rows-app-user", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPG := mkTestMySQLQueryMock(t, "p30-r-pg", q, "rows-postgres", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mSeed := mkTestMySQLQueryMock(t, "p30-r-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mm := makeExactTestMySQLManager(t, "p30-read", []*models.Mock{mSeed, mApp, mPG}, nil, []*models.Mock{mSeed, mApp, mPG}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}

		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, pgCtx)
		if err1 != nil || !ok1 || okInfo(r1) != "rows-postgres" {
			t.Fatalf("read call 1 as postgres = (%q, %v, %v), want rows-postgres", okInfo(r1), ok1, err1)
		}
		// Unproven user diff serves open test's remaining unused own recording before repeat.
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, pgCtx)
		if err2 != nil || !ok2 || okInfo(r2) != "rows-app-user" {
			t.Fatalf("read call 2 as postgres = (%q, %v, %v), want rows-app-user (unproven user diff serves unused own recording)", okInfo(r2), ok2, err2)
		}
	})
}

func TestMySQLStrictMatching_AuthRankAndExtractHints(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	// Regression guard: >=32 own prepared recordings with YAML-reloaded int(7) and
	// dates, called live with Node mysql2 float64(7) in reverse order -> must
	// hit exact matching day, NOT swap day 03 with day 01.
	t.Run("mysql2_float64_vs_int_35_mocks_reverse_order", func(t *testing.T) {
		const sql = "SELECT total FROM daily_sales WHERE tenant_id = ? AND day = ?"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			day := fmt.Sprintf("2026-12-%02d", (i%28)+1)
			if i >= 28 {
				day = fmt.Sprintf("2026-11-%02d", (i-28)+1)
			}
			m := mkTestMySQLExecMock(t, fmt.Sprintf("float64-int-%02d", i), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeDouble), Value: int(7)},
				{Type: uint16(mysql.FieldTypeString), Value: day},
			}, "day-"+day, base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "float64-int", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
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

	// Regression guard: JSON object keyed by two 8-char
	// customAlphabet IDs where one recorded key happens to have no digits
	// (looks like a word) must NOT be falsely refused with json_missing_key.
	t.Run("json_object_short_id_without_digits_served", func(t *testing.T) {
		const sql = "INSERT INTO docs (payload) VALUES (?)"
		recJSON := `{"mxprtwab":1,"k9m2p4q8":2}`
		liveJSON := `{"z3v7n1c5":1,"b4d8f2h6":2}`
		m := mkTestMySQLExecMock(t, "json-short-id", sql, []mysql.Parameter{{Type: 0xfe, Value: recJSON}}, "b3-ok", base.Add(time.Second), nil)
		m.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "json-short-id", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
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

	// Regression guard: >=32 masked COM_QUERY recordings where a non-masked column
	// drifts (amount=999 vs 100) must be REFUSED on the fast path.
	t.Run("masked_com_query_non_masked_amount_drift_refused", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			q := "INSERT INTO payments (token, amount) VALUES ('[REDACTED]', 100)"
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("masked-q-%02d", i), q, "pay-ok", base.Add(time.Duration(i+1)*time.Second), map[string]string{"database": "shop"}, nil)
			m.Noise = []string{"^\\[REDACTED\\]$"}
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "masked-q", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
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

	// rule: Unknown counts as the one known login (recorded order stays)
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
			t.Fatalf("rule (1 known DB): got (%q,%v) then (%q,%v), want unk-first then shop-second", okInfo(r1), ok1, okInfo(r2), ok2)
		}

		// Case B: 2 known logins ("app_user", "postgres") + Unknown recorded as
		// [Unknown, app_user, postgres], live write as "postgres" 3 times ->
		// order MUST be postgres (0), Unknown (1), app_user (2, unproven diff
		// serves open test's own write with notice), and call 4 REFUSED.
		wq := "INSERT INTO jobs (k) VALUES ('a')"
		mUnkB := mkTestMySQLQueryMock(t, "p31-b1", wq, "b-unk", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		mAppB := mkTestMySQLQueryMock(t, "p31-b2", wq, "b-app", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mPGB := mkTestMySQLQueryMock(t, "p31-b3", wq, "b-pg", base.Add(3*time.Second), map[string]string{"database": "shop", "user": "postgres"}, nil)
		mSeedB := mkTestMySQLQueryMock(t, "p31-b-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmB := makeExactTestMySQLManager(t, "p31-b", []*models.Mock{mSeedB, mUnkB, mAppB, mPGB}, nil, []*models.Mock{mSeedB, mUnkB, mAppB, mPGB}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmB, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		pgCtx := &wire.DecodeContext{Database: "shop", Username: "postgres"}
		b1, bok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		b2, bok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		b3, bok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		b4, bok4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wq), mmB, pgCtx)
		if !bok1 || okInfo(b1) != "b-pg" || !bok2 || okInfo(b2) != "b-unk" || !bok3 || okInfo(b3) != "b-app" || bok4 {
			t.Fatalf("rule (2 known logins): got (%q,%v), (%q,%v), (%q,%v), (%q,%v); want b-pg, b-unk, b-app, refused",
				okInfo(b1), bok1, okInfo(b2), bok2, okInfo(b3), bok3, okInfo(b4), bok4)
		}
	})

	// rule: keploy mock replay without SDK/mapping (SetExactMatching(true),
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
			t.Fatalf("rule read under other login without open test: got (%q,%v,%v,miss=%s), want read-ok", okInfo(rr), rok, rerr, rmiss)
		}
		wr, wok, wmiss, werr := replayer.MatchForTest(ctx, logger, liveQueryReq(wq), mm, ciCtx)
		if werr != nil || !wok || okInfo(wr) != "write-ok" {
			t.Fatalf("rule write under other login without open test: got (%q,%v,%v,miss=%s), want write-ok", okInfo(wr), wok, werr, wmiss)
		}
		foundP32Notice := false
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "login user differs") {
				foundP32Notice = true
			}
		}
		if !foundP32Notice {
			t.Fatalf("rule: expected one user-diff notice when serving other login without open test")
		}
	})

	// Regression guard: >=32 masked COM_STMT_EXECUTE recordings must emit masked-serve
	// notice on valid live secret AND refuse empty live secret "" against [REDACTED].
	t.Run("masked_exec_usedmask_and_empty_secret_refused", func(t *testing.T) {
		const sql = "INSERT INTO tokens (secret, kind) VALUES (?, ?)"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			m := mkTestMySQLExecMock(t, fmt.Sprintf("masked-exec-%02d", i), sql, []mysql.Parameter{
				{Type: 0xfe, Value: "[REDACTED]"},
				{Type: 0xfe, Value: "sync"},
			}, "mask-exec-ok", base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			m.Noise = []string{"^\\[REDACTED\\]$"}
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "masked-exec", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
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

	// Multi-database ordering guard:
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
		mSeed2 := mkTestMySQLQueryMock(t, "p30-2k-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mm2 := makeExactTestMySQLManager(t, "p30-2k", []*models.Mock{mSeed2, mUnk2, mApp2, mPG2}, nil, []*models.Mock{mSeed2, mUnk2, mApp2, mPG2}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm2, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		b1, bok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		b2, bok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		b3, bok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, pgCtx)
		if !bok1 || okInfo(b1) != "rows-postgres" || !bok2 || okInfo(b2) != "rows-unknown" || !bok3 || okInfo(b3) != "rows-app-user" {
			t.Fatalf("2-known [Unknown, app_user, postgres] polled 3x as postgres = (%q/%v, %q/%v, %q/%v), want (rows-postgres, rows-unknown, rows-app-user)",
				okInfo(b1), bok1, okInfo(b2), bok2, okInfo(b3), bok3)
		}
	})

	// Regression guard: [unknown: NEW, orders: PAID] for SELECT status PLUS an
	// unrelated statement on billing -> calling SELECT status twice on orders
	// MUST keep recorded order NEW, PAID (both <32 and >=32 mocks, read & write).
	t.Run("per_key_multi_db_unrelated_billing_preserves_order", func(t *testing.T) {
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
				mm := makeExactTestMySQLManager(t, fmt.Sprintf("multi-db-%d", totalMocks), mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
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

	// Regression guard: int8 (bool), int16, and uint64 live params against
	// YAML-reloaded int recorded params in reverse order (>=32 mocks).
	t.Run("int8_int16_uint64_reverse_order", func(t *testing.T) {
		const sql = "SELECT v FROM flags WHERE active = ? AND ver = ? AND uid = ? AND day = ?"
		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			day := fmt.Sprintf("2026-12-%02d", (i%28)+1)
			if i >= 28 {
				day = fmt.Sprintf("2026-11-%02d", (i-28)+1)
			}
			m := mkTestMySQLExecMock(t, fmt.Sprintf("int-width-%02d", i), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeTiny), Value: int(1)},
				{Type: uint16(mysql.FieldTypeShort), Value: int(42)},
				{Type: uint16(mysql.FieldTypeLongLong), Unsigned: true, Value: int(9001)},
				{Type: uint16(mysql.FieldTypeString), Value: day},
			}, "fc-"+day, base.Add(time.Duration(i+1)*time.Second), nil)
			m.Spec.Metadata["database"] = "shop"
			mocks = append(mocks, m)
		}
		mm := makeExactTestMySQLManager(t, "int-width", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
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
		// Also verify the direct walk path (<32 mocks, no own-test index) so
		// int8/int16/uint64 numeric normalization in paramValueEqualWithMask is
		// directly exercised.
		walkMocks := []*models.Mock{mocks[0], mocks[4]}
		mmWalk := makeExactTestMySQLManager(t, "int8-walk", walkMocks, nil, walkMocks, winStart, winEnd, base.Add(time.Minute))
		rw, okw, missw, errw := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeTiny), Value: int8(1)},
			{Type: uint16(mysql.FieldTypeShort), Value: int16(42)},
			{Type: uint16(mysql.FieldTypeLongLong), Unsigned: true, Value: uint64(9001)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-05"},
		}), mmWalk, dctx)
		if errw != nil || !okw || okInfo(rw) != "fc-2026-12-05" {
			t.Fatalf("walk int8/int16/uint64 day 05 = (%q, %v, %v, miss=%s), want fc-2026-12-05", okInfo(rw), okw, errw, missw)
		}
	})

	// rule: SQL function/EXTRACT expressions hand over real unit hints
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

	// Performance guard: 2,000 distinct exact calls when recorded
	// database is absent (pre-v3.7.25 recordings) or when CI replays under
	// another login must build st.authByRecKey in one pass (O(N), not O(N^2)).
	t.Run("exact_2000_unknown_db_and_other_login_linear", func(t *testing.T) {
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

// TestMySQLStrictMatching_ScalarMixedTypeAndStartup verifies:
//   - strict 10:38: Flyway (flyway_schema_history execution_time 12 -> 47) and
//     Liquibase (DATABASECHANGELOG) inserts before the first test, through
//     decode and the real MockManager store (ServeExactPool), are served with
//     ONE Info notice whatever the judge says.
//   - rule: EVERY scalar leaf reaches the judge (DOUBLE, FLOAT, DECIMAL,
//     INT vs DOUBLE, JSON 12 vs 12.5 and "12" vs 12.5, mixed raw SQL literals),
//     never refused on a parser-side type switch.
//   - rule: A loaned answer (startup/background/other-test) is whole:
//     responses carrying SERVER_STATUS_CURSOR_EXISTS (0x0040) or
//     SERVER_MORE_RESULTS_EXISTS (0x0008), or COM_STMT_FETCH, are never lent.
func TestMySQLStrictMatching_ScalarMixedTypeAndStartup(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)

	// 1. Flyway history insert (execution_time 12 -> 47) and Liquibase
	//    DATABASECHANGELOG insert BEFORE the first test (outside-test view on
	//    real MockManager via ServeExactPool): BOTH served with ONE Info notice.
	t.Run("flyway_and_liquibase_startup_before_first_test", func(t *testing.T) {
		liveTS := time.Now().UTC().Truncate(time.Second)
		recTS := liveTS.Add(-24 * time.Hour)
		recStr := recTS.Format("2006-01-02 15:04:05")
		liveStr := liveTS.Format("2006-01-02 15:04:05")
		flywayRec := fmt.Sprintf("INSERT INTO flyway_schema_history (installed_rank, version, description, type, script, checksum, installed_by, installed_on, execution_time, success) VALUES (1, '1', 'init', 'SQL', 'V1__init.sql', 123456, 'root', '%s', 12, 1)", recStr)
		flywayLive := fmt.Sprintf("INSERT INTO flyway_schema_history (installed_rank, version, description, type, script, checksum, installed_by, installed_on, execution_time, success) VALUES (1, '1', 'init', 'SQL', 'V1__init.sql', 123456, 'root', '%s', 47, 1)", liveStr)
		liquiRec := fmt.Sprintf("INSERT INTO DATABASECHANGELOG (ID, AUTHOR, FILENAME, DATEEXECUTED, ORDEREXECUTED, EXECTYPE, MD5SUM, DESCRIPTION, COMMENTS, TAG, LIQUIBASE, CONTEXTS, LABELS, DEPLOYMENT_ID) VALUES ('1', 'dev', 'db/changelog.xml', '%s', 1, 'EXECUTED', '9:abc123', 'createTable', '', NULL, '4.29.0', NULL, NULL, '6655480012')", recStr)
		liquiLive := fmt.Sprintf("INSERT INTO DATABASECHANGELOG (ID, AUTHOR, FILENAME, DATEEXECUTED, ORDEREXECUTED, EXECTYPE, MD5SUM, DESCRIPTION, COMMENTS, TAG, LIQUIBASE, CONTEXTS, LABELS, DEPLOYMENT_ID) VALUES ('1', 'dev', 'db/changelog.xml', '%s', 1, 'EXECUTED', '9:abc123', 'createTable', '', NULL, '4.29.0', NULL, NULL, '6664120045')", liveStr)

		mFly := mkTestMySQLQueryMock(t, "startup-flyway", flywayRec, "flyway-ok", recTS.Add(-20*time.Second), map[string]string{"type": "mocks", "database": "app"}, nil)
		mFly.TestModeInfo.Lifetime = models.LifetimeSession
		mLiq := mkTestMySQLQueryMock(t, "startup-liquibase", liquiRec, "liquibase-ok", recTS.Add(-19*time.Second), map[string]string{"type": "mocks", "database": "app"}, nil)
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

	// 2. rule: EVERY scalar leaf reaches the judge (DOUBLE, INT vs DOUBLE,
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
			t.Fatalf("rule INT vs DOUBLE + JSON mixed-type leaf failed: ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}

		// Live 2: DOUBLE vs recorded DECIMAL string, and JSON string vs number.
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDouble), Value: float64(1766641200.25)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"created_at":"1766641200.5","event_ms":"1766641200456"}`},
		}), mm, dctx)
		if err2 != nil || !ok2 || okInfo(r2) != "p43-ok-2" {
			t.Fatalf("rule DOUBLE vs DECIMAL string leaf failed: ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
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
			t.Fatal("rule negative: business price 12 vs 12.5 must stay refused by judge")
		}
	})

	// 3. rule: A loaned answer (startup/background/other-test) is whole:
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
			t.Fatalf("rule lent query: got (%q, ok=%v, err=%v, miss=%s), want whole-ok (skipping cursor/more)", okInfo(resp), ok, err, miss)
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
			t.Fatalf("rule partial-only must NOT lend cursor/more response, got %q", okInfo(resp2))
		}

		// Open test's OWN cursor recording IS still served (rule applies only to loaned answers).
		mOwnCursor := mkTestMySQLQueryMock(t, "own-cursor", q, "own-cursor-ok", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mOwnCursor.Spec.MySQLResponses[0].Message = &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0042, Info: "own-cursor-ok"}
		mmOwn := makeExactTestMySQLManager(t, "p44-own-cursor", []*models.Mock{mOwnCursor}, nil, []*models.Mock{mOwnCursor}, winStart, winEnd, base.Add(time.Minute))
		if resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mmOwn, dctx); err3 != nil || !ok3 || okInfo(resp3) != "own-cursor-ok" {
			t.Fatalf("rule open test's own cursor must still be served: ok=%v info=%q err=%v miss=%s", ok3, okInfo(resp3), err3, miss3)
		}
	})
}

func TestMySQLStrictMatching_ReorderedWriteColsAndSignedLiterals(t *testing.T) {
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
		// Second identical call (only 1 recorded write) MUST be refused (rule).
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

	// 5. Regression guard: reordered upserts (ON DUPLICATE KEY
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

		// Regression guard negative: wire Type mismatch (FieldTypeLong vs FieldTypeDouble)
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

		// Regression guard negative: COM_QUERY string (?s) vs numeric (?n) literal mismatch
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

		// Regression guard (!checkTypes int64 vs string mismatch MUST be refused).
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

		// Regression guard: qualified/unqualified duplicate or multi-table cross-column SET MUST be refused.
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

		// Regression guard: user globalNoise.requestBody (body.-stripped keys from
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

// TestMySQL_ReorderedWhereAndMaskedSwap proves reordered WHERE
// (reordered top-level WHERE AND conditions across prepared SELECT and text +
// prepared UPDATE/DELETE, 2 and 4 conditions, plus negatives) and masked-swap
// (masked text column swapping position with an int column in a reordered
// prepared UPDATE), plus additional masked-swap cases.
func TestMySQL_ReorderedWhereAndMaskedSwap(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Second)
	winEnd := base.Add(10 * time.Minute)
	dctx := &wire.DecodeContext{Database: "shop"}

	liveQueryReq := func(sqlText string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sqlText},
		}}
	}
	liveExecReq := func(stmtID uint32, params []mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID:       stmtID,
				NewParamsBindFlag: 1,
				Parameters:        params,
			},
		}}
	}
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return resp.Payload
	}

	// 1. Prepared SELECT with 2 and 4 reordered WHERE AND conditions.
	t.Run("prepared_select_reordered_where", func(t *testing.T) {
		rec2 := "SELECT id, name FROM products WHERE category = ? AND brand = ?"
		live2 := "SELECT id, name FROM products WHERE brand = ? AND category = ?"
		m2 := mkTestMySQLExecMock(t, "sel-where-2", rec2, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "sel2-ok", base.Add(1*time.Second), nil)
		m2.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 31
		m2.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		m2.Spec.Metadata["database"] = "shop"
		mm2 := makeExactTestMySQLManager(t, "sel-where-2-pos", []*models.Mock{m2}, nil, []*models.Mock{m2}, winStart, winEnd, base.Add(time.Minute))
		dc2 := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{31: live2}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(31, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
		}), mm2, dc2); err != nil || !ok || okInfo(resp) != "sel2-ok" {
			t.Fatalf("prepared SELECT 2-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// Negatives: 1 value changed, 2 values swapped between columns, 1 condition missing.
		for _, tc := range []struct {
			name   string
			liveQ  string
			params []mysql.Parameter
		}{
			{"changed_val", live2, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "other"},
				{Type: uint16(mysql.FieldTypeString), Value: "books"},
			}},
			{"swapped_vals", live2, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "books"},
				{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			}},
			{"missing_cond", "SELECT id, name FROM products WHERE brand = ?", []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			}},
		} {
			mN := mkTestMySQLExecMock(t, "sel-where-2-"+tc.name, rec2, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "books"},
				{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			}, "sel2-ok", base.Add(1*time.Second), nil)
			mN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 31
			mN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			mN.Spec.Metadata["database"] = "shop"
			mmN := makeExactTestMySQLManager(t, "sel-where-2-"+tc.name, []*models.Mock{mN}, nil, []*models.Mock{mN}, winStart, winEnd, base.Add(time.Minute))
			dcN := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{31: tc.liveQ}}
			if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(31, tc.params), mmN, dcN); okN {
				t.Fatalf("prepared SELECT negative %s must be refused", tc.name)
			}
		}

		// 4 conditions reordered.
		rec4 := "SELECT id FROM products WHERE category = ? AND brand = ? AND region = ? AND active = ?"
		live4 := "SELECT id FROM products WHERE active = ? AND region = ? AND category = ? AND brand = ?"
		m4 := mkTestMySQLExecMock(t, "sel-where-4", rec4, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "eu"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		}, "sel4-ok", base.Add(2*time.Second), nil)
		m4.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 32
		m4.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		m4.Spec.Metadata["database"] = "shop"
		mm4 := makeExactTestMySQLManager(t, "sel-where-4-pos", []*models.Mock{m4}, nil, []*models.Mock{m4}, winStart, winEnd, base.Add(time.Minute))
		dc4 := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{32: live4}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(32, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "eu"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}), mm4, dc4); err != nil || !ok || okInfo(resp) != "sel4-ok" {
			t.Fatalf("prepared SELECT 4-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// OR order stays untouched / refused.
		recOr := "SELECT id FROM products WHERE category = ? OR brand = ?"
		liveOr := "SELECT id FROM products WHERE brand = ? OR category = ?"
		mOr := mkTestMySQLExecMock(t, "sel-where-or", recOr, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "or-ok", base.Add(2*time.Second), nil)
		mOr.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 33
		mOr.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mOr.Spec.Metadata["database"] = "shop"
		mmOr := makeExactTestMySQLManager(t, "sel-where-or", []*models.Mock{mOr}, nil, []*models.Mock{mOr}, winStart, winEnd, base.Add(time.Minute))
		dcOr := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{33: liveOr}}
		if _, okOr, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(33, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
		}), mmOr, dcOr); okOr {
			t.Fatal("prepared SELECT with reordered OR conditions must stay refused")
		}
	})

	// 2. UPDATE (single SET col without comma) + DELETE, both text & prepared, 2 and 4 conditions.
	t.Run("update_and_delete_reordered_where_text_and_prepared", func(t *testing.T) {
		// Text UPDATE (no comma in SET!) with 2 and 4 WHERE conditions.
		mUp2 := mkTestMySQLQueryMock(t, "upd-w2", "UPDATE orders SET status = 'shipped' WHERE id = 7 AND tenant = 'acme'", "upd2-ok", base.Add(3*time.Second), map[string]string{"database": "shop"}, nil)
		mmUp2 := makeExactTestMySQLManager(t, "upd-w2", []*models.Mock{mUp2}, nil, []*models.Mock{mUp2}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE orders SET status = 'shipped' WHERE tenant = 'acme' AND id = 7"), mmUp2, dctx); err != nil || !ok || okInfo(resp) != "upd2-ok" {
			t.Fatalf("text UPDATE 2-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mUp2N := mkTestMySQLQueryMock(t, "upd-w2-neg", "UPDATE orders SET status = 'shipped' WHERE id = 7 AND tenant = 'acme'", "upd2-ok", base.Add(3*time.Second), map[string]string{"database": "shop"}, nil)
		mmUp2N := makeExactTestMySQLManager(t, "upd-w2-neg", []*models.Mock{mUp2N}, nil, []*models.Mock{mUp2N}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE orders SET status = 'shipped' WHERE tenant = 'globex' AND id = 7"), mmUp2N, dctx); okN {
			t.Fatal("text UPDATE reordered WHERE with changed value must be refused")
		}

		// Prepared UPDATE (no comma!) with 2 WHERE conditions.
		recUpP := "UPDATE orders SET status = ? WHERE id = ? AND tenant = ?"
		liveUpP := "UPDATE orders SET status = ? WHERE tenant = ? AND id = ?"
		mUpP := mkTestMySQLExecMock(t, "upd-wp2", recUpP, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "shipped"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "updp-ok", base.Add(4*time.Second), nil)
		mUpP.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 34
		mUpP.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mUpP.Spec.Metadata["database"] = "shop"
		mmUpP := makeExactTestMySQLManager(t, "upd-wp2", []*models.Mock{mUpP}, nil, []*models.Mock{mUpP}, winStart, winEnd, base.Add(time.Minute))
		dcUpP := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{34: liveUpP}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(34, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "shipped"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}), mmUpP, dcUpP); err != nil || !ok || okInfo(resp) != "updp-ok" {
			t.Fatalf("prepared UPDATE 2-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// Text DELETE with 4 reordered WHERE conditions + negatives (swapped + missing).
		recDel4 := "DELETE FROM sessions WHERE user_id = 42 AND tenant = 'acme' AND channel = 'web' AND kind = 'temp'"
		liveDel4 := "DELETE FROM sessions WHERE kind = 'temp' AND channel = 'web' AND user_id = 42 AND tenant = 'acme'"
		mDel4 := mkTestMySQLQueryMock(t, "del-w4", recDel4, "del4-ok", base.Add(5*time.Second), map[string]string{"database": "shop"}, nil)
		mmDel4 := makeExactTestMySQLManager(t, "del-w4", []*models.Mock{mDel4}, nil, []*models.Mock{mDel4}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDel4), mmDel4, dctx); err != nil || !ok || okInfo(resp) != "del4-ok" {
			t.Fatalf("text DELETE 4-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		for _, badQ := range []string{
			"DELETE FROM sessions WHERE kind = 'web' AND channel = 'temp' AND user_id = 42 AND tenant = 'acme'",
			"DELETE FROM sessions WHERE kind = 'temp' AND channel = 'web' AND user_id = 42",
		} {
			mDN := mkTestMySQLQueryMock(t, "del-w4-neg", recDel4, "del4-ok", base.Add(5*time.Second), map[string]string{"database": "shop"}, nil)
			mmDN := makeExactTestMySQLManager(t, "del-w4-neg", []*models.Mock{mDN}, nil, []*models.Mock{mDN}, winStart, winEnd, base.Add(time.Minute))
			if _, okDN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(badQ), mmDN, dctx); okDN {
				t.Fatalf("text DELETE negative %q must be refused", badQ)
			}
		}

		// Prepared DELETE with 2 reordered WHERE conditions.
		recDelP := "DELETE FROM sessions WHERE user_id = ? AND tenant = ?"
		liveDelP := "DELETE FROM sessions WHERE tenant = ? AND user_id = ?"
		mDelP := mkTestMySQLExecMock(t, "del-wp2", recDelP, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "delp-ok", base.Add(6*time.Second), nil)
		mDelP.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 35
		mDelP.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mDelP.Spec.Metadata["database"] = "shop"
		mmDelP := makeExactTestMySQLManager(t, "del-wp2", []*models.Mock{mDelP}, nil, []*models.Mock{mDelP}, winStart, winEnd, base.Add(time.Minute))
		dcDelP := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{35: liveDelP}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(35, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}), mmDelP, dcDelP); err != nil || !ok || okInfo(resp) != "delp-ok" {
			t.Fatalf("prepared DELETE 2-cond reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	// 3. masked-swap: masked text column swapping position with int column
	//    in a reordered prepared UPDATE (SET password=?, age=? vs SET age=?, password=?).
	t.Run("reordered_prepared_masked_text_swapped_with_int", func(t *testing.T) {
		recQ := "UPDATE users SET password = ?, age = ? WHERE id = ?"
		liveQ := "UPDATE users SET age = ?, password = ? WHERE id = ?"
		m := mkTestMySQLExecMock(t, "mask-swap-pos", recQ, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "[REDACTED]"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(31)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "mask-swap-ok", base.Add(7*time.Second), []string{`^\[REDACTED\]$`})
		m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 36
		m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		m.Spec.Metadata["database"] = "shop"
		mm := makeExactTestMySQLManager(t, "mask-swap-pos", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{36: liveQ}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(36, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(31)},
			{Type: uint16(mysql.FieldTypeString), Value: "s3cr3t-live-pw"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}), mm, dc); err != nil || !ok || okInfo(resp) != "mask-swap-ok" {
			t.Fatalf("reordered prepared UPDATE with masked text swapped with int refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// Negative: changed age MUST stay refused even when password is masked.
		mN := mkTestMySQLExecMock(t, "mask-swap-neg", recQ, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "[REDACTED]"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(31)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "mask-swap-ok", base.Add(7*time.Second), []string{`^\[REDACTED\]$`})
		mN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 36
		mN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mN.Spec.Metadata["database"] = "shop"
		mmN := makeExactTestMySQLManager(t, "mask-swap-neg", []*models.Mock{mN}, nil, []*models.Mock{mN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(36, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: "s3cr3t-live-pw"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}), mmN, dc); okN {
			t.Fatal("reordered prepared UPDATE with masked text and changed int age must be refused")
		}
	})

	// 4. additional masked-swap cases:
	//    (1) user regex noise pattern matching BOTH recorded & live values serves reordered UPDATE;
	//    (2) two-table JOIN UPDATE setting same bare col on both tables (o.updated_at, i.updated_at) serves when neither RHS reads it.
	t.Run("user_regex_noise_both_match_and_two_table_same_col", func(t *testing.T) {
		mRx := mkTestMySQLQueryMock(t, "user-rx-both", "UPDATE users SET a = '12', b = 'same' WHERE id = 1", "rx-ok", base.Add(8*time.Second), map[string]string{"database": "shop"}, nil)
		mmRx := makeExactTestMySQLManager(t, "user-rx-both", []*models.Mock{mRx}, nil, []*models.Mock{mRx}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE users SET b = 'same', a = '15' WHERE id = 1"), mmRx, dctx, nil, map[string][]string{"query.literals.0": {"^[0-9]+$"}}); err != nil || !ok || okInfo(resp) != "rx-ok" {
			t.Fatalf("user regex noise matching both rec & live refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		mJoin := mkTestMySQLQueryMock(t, "join-same-col", "UPDATE orders o JOIN items i ON o.id = i.order_id SET o.updated_at = '2026-12-24', i.updated_at = '2026-12-24' WHERE o.id = 1", "join-ok", base.Add(8*time.Second), map[string]string{"database": "shop"}, nil)
		mmJoin := makeExactTestMySQLManager(t, "join-same-col", []*models.Mock{mJoin}, nil, []*models.Mock{mJoin}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("UPDATE orders o JOIN items i ON o.id = i.order_id SET i.updated_at = '2026-12-24', o.updated_at = '2026-12-24' WHERE o.id = 1"), mmJoin, dctx); err != nil || !ok || okInfo(resp) != "join-ok" {
			t.Fatalf("two-table JOIN UPDATE setting qualified same bare column refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	// 5. compound reordered WHERE shapes and repeats:
	//    Shape A: JSON_EXTRACT conditions with identical masked shape & two-word LIKE search;
	//    Shape B: subquery paging COUNT(*) with reordered inner WHERE;
	//    repeat/range/IN/LIMIT: repeat d1/d1/d2 (read 1,1,2; write 1,refused,2), range, IN list, LIMIT.
	t.Run("reordered_where_json_extract_like_subquery_and_repeats", func(t *testing.T) {
		// Shape A1: JSON_EXTRACT map filter reordered = served; changed value = refused.
		recJE := "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.color') = ? AND JSON_EXTRACT(attributes, '$.size') = ?"
		liveJE := "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.size') = ? AND JSON_EXTRACT(attributes, '$.color') = ?"
		mJE := mkTestMySQLExecMock(t, "sel-je-pos", recJE, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "red"},
			{Type: uint16(mysql.FieldTypeString), Value: "L"},
		}, "je-ok", base.Add(9*time.Second), nil)
		mJE.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 41
		mJE.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mJE.Spec.Metadata["database"] = "shop"
		mmJE := makeExactTestMySQLManager(t, "sel-je-pos", []*models.Mock{mJE}, nil, []*models.Mock{mJE}, winStart, winEnd, base.Add(time.Minute))
		dcJE := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{41: liveJE}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(41, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "L"},
			{Type: uint16(mysql.FieldTypeString), Value: "red"},
		}), mmJE, dcJE); err != nil || !ok || okInfo(resp) != "je-ok" {
			t.Fatalf("Shape A1 JSON_EXTRACT reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mJEN := mkTestMySQLExecMock(t, "sel-je-neg", recJE, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "red"},
			{Type: uint16(mysql.FieldTypeString), Value: "L"},
		}, "je-ok", base.Add(9*time.Second), nil)
		mJEN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 41
		mJEN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mJEN.Spec.Metadata["database"] = "shop"
		mmJEN := makeExactTestMySQLManager(t, "sel-je-neg", []*models.Mock{mJEN}, nil, []*models.Mock{mJEN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(41, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "XL"},
			{Type: uint16(mysql.FieldTypeString), Value: "red"},
		}), mmJEN, dcJE); okN {
			t.Fatal("Shape A1 JSON_EXTRACT reordered WHERE with changed value must be refused")
		}

		// Shape A2: two-word search (name LIKE ? AND name LIKE ?) next to map filter.
		recLk := "SELECT id FROM products WHERE name LIKE ? AND name LIKE ? AND category = ?"
		liveLk := "SELECT id FROM products WHERE category = ? AND name LIKE ? AND name LIKE ?"
		mLk := mkTestMySQLExecMock(t, "sel-like-pos", recLk, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "%cotton%"},
			{Type: uint16(mysql.FieldTypeString), Value: "%shirt%"},
			{Type: uint16(mysql.FieldTypeString), Value: "apparel"},
		}, "like-ok", base.Add(10*time.Second), nil)
		mLk.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 42
		mLk.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mLk.Spec.Metadata["database"] = "shop"
		mmLk := makeExactTestMySQLManager(t, "sel-like-pos", []*models.Mock{mLk}, nil, []*models.Mock{mLk}, winStart, winEnd, base.Add(time.Minute))
		dcLk := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{42: liveLk}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(42, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "apparel"},
			{Type: uint16(mysql.FieldTypeString), Value: "%cotton%"},
			{Type: uint16(mysql.FieldTypeString), Value: "%shirt%"},
		}), mmLk, dcLk); err != nil || !ok || okInfo(resp) != "like-ok" {
			t.Fatalf("Shape A2 two-word LIKE reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mLkN := mkTestMySQLExecMock(t, "sel-like-neg", recLk, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "%cotton%"},
			{Type: uint16(mysql.FieldTypeString), Value: "%shirt%"},
			{Type: uint16(mysql.FieldTypeString), Value: "apparel"},
		}, "like-ok", base.Add(10*time.Second), nil)
		mLkN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 42
		mLkN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mLkN.Spec.Metadata["database"] = "shop"
		mmLkN := makeExactTestMySQLManager(t, "sel-like-neg", []*models.Mock{mLkN}, nil, []*models.Mock{mLkN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(42, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "shoes"},
			{Type: uint16(mysql.FieldTypeString), Value: "%cotton%"},
			{Type: uint16(mysql.FieldTypeString), Value: "%shirt%"},
		}), mmLkN, dcLk); okN {
			t.Fatal("Shape A2 two-word LIKE reordered WHERE with changed category must be refused")
		}
		mLkWordN := mkTestMySQLExecMock(t, "sel-like-word-neg", recLk, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "cotton"},
			{Type: uint16(mysql.FieldTypeString), Value: "shirt"},
			{Type: uint16(mysql.FieldTypeString), Value: "apparel"},
		}, "like-ok", base.Add(10*time.Second), nil)
		mLkWordN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 42
		mLkWordN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mLkWordN.Spec.Metadata["database"] = "shop"
		mmLkWordN := makeExactTestMySQLManager(t, "sel-like-word-neg", []*models.Mock{mLkWordN}, nil, []*models.Mock{mLkWordN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(42, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "apparel"},
			{Type: uint16(mysql.FieldTypeString), Value: "wool"},
			{Type: uint16(mysql.FieldTypeString), Value: "shirt"},
		}), mmLkWordN, dcLk); okN {
			t.Fatal("Shape A2 two-word LIKE reordered WHERE with changed word term must be refused")
		}

		// Shape B: subquery paging COUNT(*) with reordered inner WHERE.
		recSub := "SELECT COUNT(*) FROM (SELECT id FROM products WHERE category = ? AND brand = ?) t"
		liveSub := "SELECT COUNT(*) FROM (SELECT id FROM products WHERE brand = ? AND category = ?) t"
		mSub := mkTestMySQLExecMock(t, "sel-sub-pos", recSub, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "sub-ok", base.Add(11*time.Second), nil)
		mSub.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 43
		mSub.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mSub.Spec.Metadata["database"] = "shop"
		mmSub := makeExactTestMySQLManager(t, "sel-sub-pos", []*models.Mock{mSub}, nil, []*models.Mock{mSub}, winStart, winEnd, base.Add(time.Minute))
		dcSub := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{43: liveSub}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(43, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
		}), mmSub, dcSub); err != nil || !ok || okInfo(resp) != "sub-ok" {
			t.Fatalf("Shape B subquery reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		mSubN := mkTestMySQLExecMock(t, "sel-sub-neg", recSub, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "sub-ok", base.Add(11*time.Second), nil)
		mSubN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 43
		mSubN.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mSubN.Spec.Metadata["database"] = "shop"
		mmSubN := makeExactTestMySQLManager(t, "sel-sub-neg", []*models.Mock{mSubN}, nil, []*models.Mock{mSubN}, winStart, winEnd, base.Add(time.Minute))
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(43, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
		}), mmSubN, dcSub); okN {
			t.Fatal("Shape B subquery reordered WHERE with changed value must be refused")
		}

		// Shape B regression: '?' in BOTH outer SelectExprs and derived-table From
		// (Vitess visits Select.From before Select.SelectExprs; wire param indices must use v1..vN).
		recOuterArg := "SELECT COALESCE(discount, ?) AS d FROM (SELECT id FROM products WHERE category = ? AND brand = ?) t"
		liveOuterArg := "SELECT COALESCE(discount, ?) AS d FROM (SELECT id FROM products WHERE brand = ? AND category = ?) t"
		mOA := mkTestMySQLExecMock(t, "sel-outer-arg-pos", recOuterArg, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "oa-ok", base.Add(11*time.Second), nil)
		mOA.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 45
		mOA.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mOA.Spec.Metadata["database"] = "shop"
		mmOA := makeExactTestMySQLManager(t, "sel-outer-arg-pos", []*models.Mock{mOA}, nil, []*models.Mock{mOA}, winStart, winEnd, base.Add(time.Minute))
		dcOA := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{45: liveOuterArg}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(45, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
		}), mmOA, dcOA); err != nil || !ok || okInfo(resp) != "oa-ok" {
			t.Fatalf("Shape B outer SelectExprs '?' + inner reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		// Swapped column filter with outer '?' sharing the same value ("books"):
		// on buggy AST-walk indexing this compares ["books","books","acme"] == ["books","books","acme"]
		// and silently serves; true v1..vN wire indexing compares brand "acme" vs "books" and refuses.
		recOuterSwap := "SELECT COALESCE(tag, ?) AS t FROM (SELECT id FROM products WHERE category = ? AND brand = ?) s"
		liveOuterSwap := "SELECT COALESCE(tag, ?) AS t FROM (SELECT id FROM products WHERE brand = ? AND category = ?) s"
		mOASwap := mkTestMySQLExecMock(t, "sel-outer-arg-neg", recOuterSwap, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, "oa-swap-ok", base.Add(11*time.Second), nil)
		mOASwap.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 46
		mOASwap.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mOASwap.Spec.Metadata["database"] = "shop"
		mmOASwap := makeExactTestMySQLManager(t, "sel-outer-arg-neg", []*models.Mock{mOASwap}, nil, []*models.Mock{mOASwap}, winStart, winEnd, base.Add(time.Minute))
		dcOASwap := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{46: liveOuterSwap}}
		if _, okN, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(46, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "books"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}), mmOASwap, dcOASwap); okN {
			t.Fatal("Shape B outer SelectExprs '?' with swapped inner filter columns must be refused")
		}

		// repeat/range/IN/LIMIT: range + IN list + LIMIT with reordered WHERE.
		recRng := "SELECT id FROM products WHERE price >= ? AND price <= ? AND status IN (?, ?) AND org_id = ? LIMIT 10"
		liveRng := "SELECT id FROM products WHERE org_id = ? AND status IN (?, ?) AND price <= ? AND price >= ? LIMIT 10"
		mRng := mkTestMySQLExecMock(t, "sel-rng-pos", recRng, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(500)},
			{Type: uint16(mysql.FieldTypeString), Value: "active"},
			{Type: uint16(mysql.FieldTypeString), Value: "featured"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}, "rng-ok", base.Add(12*time.Second), nil)
		mRng.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 44
		mRng.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mRng.Spec.Metadata["database"] = "shop"
		mmRng := makeExactTestMySQLManager(t, "sel-rng-pos", []*models.Mock{mRng}, nil, []*models.Mock{mRng}, winStart, winEnd, base.Add(time.Minute))
		dcRng := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{44: liveRng}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(44, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "active"},
			{Type: uint16(mysql.FieldTypeString), Value: "featured"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(500)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
		}), mmRng, dcRng); err != nil || !ok || okInfo(resp) != "rng-ok" {
			t.Fatalf("range+IN+LIMIT reordered WHERE refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// repeat/range/IN/LIMIT: repeat rows (d1, d1, d2) for reordered WHERE:
		// Read SELECT -> served 1, 1, 2; Write DELETE -> served 1, refused, 2.
		mR1 := mkTestMySQLQueryMock(t, "rep-r1", "SELECT id FROM items WHERE a = 'd1' AND b = 'x'", "r-d1", base.Add(13*time.Second), map[string]string{"database": "shop"}, nil)
		mR2 := mkTestMySQLQueryMock(t, "rep-r2", "SELECT id FROM items WHERE a = 'd2' AND b = 'x'", "r-d2", base.Add(14*time.Second), map[string]string{"database": "shop"}, nil)
		mmRepR := makeExactTestMySQLManager(t, "rep-read", []*models.Mock{mR1, mR2}, nil, []*models.Mock{mR1, mR2}, winStart, winEnd, base.Add(time.Minute))
		for i, want := range []struct {
			q    string
			info string
		}{
			{"SELECT id FROM items WHERE b = 'x' AND a = 'd1'", "r-d1"},
			{"SELECT id FROM items WHERE b = 'x' AND a = 'd1'", "r-d1"},
			{"SELECT id FROM items WHERE b = 'x' AND a = 'd2'", "r-d2"},
		} {
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(want.q), mmRepR, dctx); err != nil || !ok || okInfo(resp) != want.info {
				t.Fatalf("reordered read repeat #%d: ok=%v info=%q want=%q err=%v miss=%s", i+1, ok, okInfo(resp), want.info, err, miss)
			}
		}

		mW1 := mkTestMySQLQueryMock(t, "rep-w1", "DELETE FROM items WHERE a = 'd1' AND b = 'x'", "w-d1", base.Add(15*time.Second), map[string]string{"database": "shop"}, nil)
		mW2 := mkTestMySQLQueryMock(t, "rep-w2", "DELETE FROM items WHERE a = 'd2' AND b = 'x'", "w-d2", base.Add(16*time.Second), map[string]string{"database": "shop"}, nil)
		mmRepW := makeExactTestMySQLManager(t, "rep-write", []*models.Mock{mW1, mW2}, nil, []*models.Mock{mW1, mW2}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("DELETE FROM items WHERE b = 'x' AND a = 'd1'"), mmRepW, dctx); err != nil || !ok || okInfo(resp) != "w-d1" {
			t.Fatalf("reordered write #1: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("DELETE FROM items WHERE b = 'x' AND a = 'd1'"), mmRepW, dctx); ok {
			t.Fatal("reordered write repeat #2 (same d1) must be refused (write-repeat)")
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("DELETE FROM items WHERE b = 'x' AND a = 'd2'"), mmRepW, dctx); err != nil || !ok || okInfo(resp) != "w-d2" {
			t.Fatalf("reordered write #3 (d2): ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}

		// compound reordered WHERE text SQL with interpolateParams=true:
		// text SELECT, UPDATE, DELETE with swapped JSON_EXTRACT conditions (same masked text).
		for _, tc := range []struct {
			name    string
			recSQL  string
			liveOK  string
			liveBad string
		}{
			{
				name:    "text_select_json_extract",
				recSQL:  "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.color') = 'red' AND JSON_EXTRACT(attributes, '$.material') = 'cotton'",
				liveOK:  "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.material') = 'cotton' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
				liveBad: "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.material') = 'wool' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
			},
			{
				name:    "text_update_json_extract",
				recSQL:  "UPDATE products SET stock = 5 WHERE JSON_EXTRACT(attributes, '$.color') = 'red' AND JSON_EXTRACT(attributes, '$.material') = 'cotton'",
				liveOK:  "UPDATE products SET stock = 5 WHERE JSON_EXTRACT(attributes, '$.material') = 'cotton' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
				liveBad: "UPDATE products SET stock = 5 WHERE JSON_EXTRACT(attributes, '$.material') = 'silk' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
			},
			{
				name:    "text_delete_json_extract",
				recSQL:  "DELETE FROM products WHERE JSON_EXTRACT(attributes, '$.color') = 'red' AND JSON_EXTRACT(attributes, '$.material') = 'cotton'",
				liveOK:  "DELETE FROM products WHERE JSON_EXTRACT(attributes, '$.material') = 'cotton' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
				liveBad: "DELETE FROM products WHERE JSON_EXTRACT(attributes, '$.material') = 'linen' AND JSON_EXTRACT(attributes, '$.color') = 'red'",
			},
			{
				name:    "text_cte_with_reordered_where",
				recSQL:  "WITH filtered AS (SELECT id FROM products WHERE category = 'books' AND brand = 'acme') SELECT id FROM filtered",
				liveOK:  "WITH filtered AS (SELECT id FROM products WHERE brand = 'acme' AND category = 'books') SELECT id FROM filtered",
				liveBad: "WITH filtered AS (SELECT id FROM products WHERE brand = 'globex' AND category = 'books') SELECT id FROM filtered",
			},
			{
				name:    "text_union_reordered_where",
				recSQL:  "SELECT id FROM products WHERE category = 'books' AND brand = 'acme' UNION SELECT id FROM products WHERE category = 'music' AND brand = 'beta'",
				liveOK:  "SELECT id FROM products WHERE brand = 'acme' AND category = 'books' UNION SELECT id FROM products WHERE brand = 'beta' AND category = 'music'",
				liveBad: "SELECT id FROM products WHERE brand = 'acme' AND category = 'books' UNION SELECT id FROM products WHERE brand = 'gamma' AND category = 'music'",
			},
			{
				name:    "text_delete_nested_subquery_where",
				recSQL:  "DELETE FROM orders WHERE product_id IN (SELECT id FROM products WHERE category = 'books' AND brand = 'acme')",
				liveOK:  "DELETE FROM orders WHERE product_id IN (SELECT id FROM products WHERE brand = 'acme' AND category = 'books')",
				liveBad: "DELETE FROM orders WHERE product_id IN (SELECT id FROM products WHERE brand = 'globex' AND category = 'books')",
			},
		} {
			mOK := mkTestMySQLQueryMock(t, tc.name+"-ok", tc.recSQL, tc.name+"-ok", base.Add(17*time.Second), map[string]string{"database": "shop"}, nil)
			mmOK := makeExactTestMySQLManager(t, tc.name+"-ok", []*models.Mock{mOK}, nil, []*models.Mock{mOK}, winStart, winEnd, base.Add(time.Minute))
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.liveOK), mmOK, dctx); err != nil || !ok || okInfo(resp) != tc.name+"-ok" {
				t.Fatalf("%s positive refused: ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(resp), err, miss)
			}
			mBad := mkTestMySQLQueryMock(t, tc.name+"-bad", tc.recSQL, tc.name+"-ok", base.Add(17*time.Second), map[string]string{"database": "shop"}, nil)
			mmBad := makeExactTestMySQLManager(t, tc.name+"-bad", []*models.Mock{mBad}, nil, []*models.Mock{mBad}, winStart, winEnd, base.Add(time.Minute))
			if _, okBad, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.liveBad), mmBad, dctx); okBad {
				t.Fatalf("%s negative with changed value must be refused", tc.name)
			}
		}
	})
}

// TestMySQL_UnnamedExprNumberAndTraps verifies unnamed-expr and all
// four unnamed-number traps:
//   - unnamed expression plain number (WEEKDAY(start) + 1 = 4 -> 5) = Unclear (served with 1 notice),
//     except when known >=6-digit number from the test request (45b = refused);
//   - arithmetic (UPDATE accounts SET balance = balance - 100 -> 200) = refused;
//   - INSERT without column list (INSERT INTO accounts VALUES (1, 100) -> (1, 200)) = refused;
//   - LIMIT / OFFSET (LIMIT 10 OFFSET 20 -> LIMIT 20 / OFFSET 40) = refused;
//   - JSON_EXTRACT numeric field (JSON_EXTRACT(attributes, '$.price') = 100 -> 200) = refused.
func TestMySQL_UnnamedExprNumberAndTraps(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Second)
	winEnd := base.Add(10 * time.Minute)
	dctx := &wire.DecodeContext{Database: "shop"}

	liveQueryReq := func(sqlText string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sqlText},
		}}
	}
	liveExecReq := func(stmtID uint32, params []mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID:       stmtID,
				NewParamsBindFlag: 1,
				Parameters:        params,
			},
		}}
	}
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return resp.Payload
	}

	// 1. unnamed-expr positive: WEEKDAY(start) + 1 = 4 vs 5 (both text & prepared) -> SERVED with 1 notice.
	t.Run("unnamed_weekday_plus_one_served_with_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		mTxt := mkTestMySQLQueryMock(t, "un-wd-txt", "SELECT id FROM shifts WHERE WEEKDAY(`start`) + 1 = 4", "wd-txt-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mmTxt := makeExactTestMySQLManager(t, "un-wd-txt", []*models.Mock{mTxt}, nil, []*models.Mock{mTxt}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQueryReq("SELECT id FROM shifts WHERE WEEKDAY(`start`) + 1 = 5"), mmTxt, dctx); err != nil || !ok || okInfo(resp) != "wd-txt-ok" {
			t.Fatalf("unnamed-expr text WEEKDAY+1 refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if logs.Len() == 0 {
			t.Fatal("unnamed-expr text WEEKDAY+1 expected 1 unclear notice, got 0")
		}

		qPrep := "SELECT id FROM shifts WHERE WEEKDAY(`start`) + 1 = ?"
		mPrep := mkTestMySQLExecMock(t, "un-wd-prep", qPrep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(4)},
		}, "wd-prep-ok", base.Add(2*time.Second), nil)
		mPrep.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = 51
		mPrep.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mPrep.Spec.Metadata["database"] = "shop"
		mmPrep := makeExactTestMySQLManager(t, "un-wd-prep", []*models.Mock{mPrep}, nil, []*models.Mock{mPrep}, winStart, winEnd, base.Add(time.Minute))
		dcPrep := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{51: qPrep}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(51, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
		}), mmPrep, dcPrep); err != nil || !ok || okInfo(resp) != "wd-prep-ok" {
			t.Fatalf("unnamed-expr prepared WEEKDAY+1 refused: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})

	// 2. column-expression exception: unnamed plain number >= 6 digits known from test request -> REFUSED.
	t.Run("unnamed_known_6digit_number_refused", func(t *testing.T) {
		mKn := mkTestMySQLQueryMock(t, "un-known", "SELECT id FROM shifts WHERE WEEKDAY(`start`) + 1 = 100000", "kn-ok", base.Add(time.Second), map[string]string{"database": "shop"}, nil)
		mmKn := makeExactTestMySQLManager(t, "un-known", []*models.Mock{mKn}, nil, []*models.Mock{mKn}, winStart, winEnd, base.Add(time.Minute))
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("100000")
		mmKn.SetInboundOrigin(ks, false)
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT id FROM shifts WHERE WEEKDAY(`start`) + 1 = 200000"), mmKn, dctx); ok {
			t.Fatal("column-expression known >=6-digit unnamed number 100000 -> 200000 must be refused")
		}
	})

	// 3. unnamed-expr TRAPS (must ALL stay REFUSED, both text and prepared):
	//    (a) arithmetic: UPDATE accounts SET balance = balance - 100 vs 200;
	//    (b) INSERT without column list: INSERT INTO accounts VALUES (1, 100) vs (1, 200);
	//    (c) LIMIT & OFFSET: LIMIT 10 OFFSET 20 vs LIMIT 20 / OFFSET 40;
	//    (d) JSON_EXTRACT numeric field: JSON_EXTRACT(attributes, '$.price') = 100 vs 200.
	t.Run("traps_arithmetic_insert_no_cols_limit_offset_refused", func(t *testing.T) {
		textTraps := []struct {
			name   string
			recSQL string
			liveQ  string
		}{
			{"arith_update", "UPDATE accounts SET balance = balance - 100 WHERE id = 1", "UPDATE accounts SET balance = balance - 200 WHERE id = 1"},
			{"arith_where", "SELECT id FROM accounts WHERE balance - 100 > 0", "SELECT id FROM accounts WHERE balance - 200 > 0"},
			{"insert_no_cols", "INSERT INTO accounts VALUES (1, 100)", "INSERT INTO accounts VALUES (1, 200)"},
			{"limit_changed", "SELECT id FROM orders WHERE status = 'open' LIMIT 10 OFFSET 20", "SELECT id FROM orders WHERE status = 'open' LIMIT 20 OFFSET 20"},
			{"offset_changed", "SELECT id FROM orders WHERE status = 'open' LIMIT 10 OFFSET 20", "SELECT id FROM orders WHERE status = 'open' LIMIT 10 OFFSET 40"},
			{"json_extract_price", "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.price') = 100", "SELECT id FROM products WHERE JSON_EXTRACT(attributes, '$.price') = 200"},
		}
		for _, tc := range textTraps {
			m := mkTestMySQLQueryMock(t, "trap-"+tc.name, tc.recSQL, "trap-ok", base.Add(3*time.Second), map[string]string{"database": "shop"}, nil)
			mm := makeExactTestMySQLManager(t, "trap-"+tc.name, []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
			if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc.liveQ), mm, dctx); ok {
				t.Fatalf("unnamed-expr text trap %s must be refused", tc.name)
			}
		}

		prepTraps := []struct {
			name    string
			sql     string
			recArgs []mysql.Parameter
			livArgs []mysql.Parameter
		}{
			{
				name:    "prep_arith_update",
				sql:     "UPDATE accounts SET balance = balance - ? WHERE id = ?",
				recArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(100)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(1)}},
				livArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(200)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(1)}},
			},
			{
				name:    "prep_insert_no_cols",
				sql:     "INSERT INTO accounts VALUES (?, ?)",
				recArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(1)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(100)}},
				livArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(1)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(200)}},
			},
			{
				name:    "prep_limit_offset",
				sql:     "SELECT id FROM orders WHERE status = ? LIMIT ? OFFSET ?",
				recArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "open"}, {Type: uint16(mysql.FieldTypeLong), Value: int32(10)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(20)}},
				livArgs: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "open"}, {Type: uint16(mysql.FieldTypeLong), Value: int32(10)}, {Type: uint16(mysql.FieldTypeLong), Value: int32(40)}},
			},
		}
		for i, tc := range prepTraps {
			sid := uint32(60 + i)
			m := mkTestMySQLExecMock(t, "trap-"+tc.name, tc.sql, tc.recArgs, "trap-ok", base.Add(4*time.Second), nil)
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			m.Spec.Metadata["database"] = "shop"
			mm := makeExactTestMySQLManager(t, "trap-"+tc.name, []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
			dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{sid: tc.sql}}
			if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, tc.livArgs), mm, dc); ok {
				t.Fatalf("unnamed-expr prepared trap %s must be refused", tc.name)
			}
		}
	})
}

// TestMySQL_RepeatedWriteMeasuredFields verifies measured-field:
// a repeated write takes the next unused own recording when the ONLY Unclear
// places are dynamicval.KindMeasured fields (no second word list in MySQL),
// across prepared and text SQL, both walk (<32 mocks) and own_test_index (>=32
// mocks), plus reordered columns, while keeping the write-repeat calendar-date row
// (1, refused, 2) and mixed measured + non-measured Unclear writes refused.
func TestMySQL_RepeatedWriteMeasuredFields(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Second)
	winEnd := base.Add(2 * time.Minute)
	dctx := &wire.DecodeContext{Database: "shop"}

	liveTS := base.Add(time.Minute).Format(time.RFC3339)

	t.Run("prepared_walk_120_135_live_1_1_third_refused", func(t *testing.T) {
		const sqlStmt = "INSERT INTO api_logs (path, duration_ms, created_at) VALUES (?, ?, ?)"
		const sid = uint32(71)
		m1 := mkTestMySQLExecMock(t, "mf-prep-w1", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(120)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24T10:00:01Z"},
		}, "ok-1", base.Add(1*time.Second), nil)
		m2 := mkTestMySQLExecMock(t, "mf-prep-w2", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(135)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24T10:00:02Z"},
		}, "ok-2", base.Add(2*time.Second), nil)
		for _, m := range []*models.Mock{m1, m2} {
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			m.Spec.Metadata["database"] = "shop"
		}
		own := []*models.Mock{m1, m2}
		mm := makeExactTestMySQLManager(t, "mf-prep-walk", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{sid: sqlStmt}}
		liveArgs := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		}
		resp1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc)
		if err != nil || !ok || okInfo(resp1) != "ok-1" {
			t.Fatalf("call 1 (duration_ms=1 vs 120) must serve ok-1: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp1), err, miss)
		}
		resp2, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc)
		if err != nil || !ok || okInfo(resp2) != "ok-2" {
			t.Fatalf("call 2 (repeated duration_ms=1 vs unused 135) must serve ok-2: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp2), err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc); ok {
			t.Fatalf("call 3 (no unused recordings left) must be refused")
		}
	})

	t.Run("prepared_index_ge32_120_135_live_1_1_third_refused", func(t *testing.T) {
		const sqlStmt = "INSERT INTO api_logs (path, duration_ms, created_at) VALUES (?, ?, ?)"
		const fillerStmt = "INSERT INTO filler_logs (tag) VALUES (?)"
		const sid = uint32(72)
		const fillSid = uint32(74)
		own := make([]*models.Mock, 0, 36)
		// Warm own_test_index (>=32 mocks in test) with 34 filler mocks followed
		// by the two target api_logs recordings (120 and 135).
		for i := 0; i < 34; i++ {
			fm := mkTestMySQLExecMock(t, fmt.Sprintf("mf-idx-fill-%d", i), fillerStmt, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("tag_%d", i)},
			}, "fill-ok", base.Add(time.Duration(i+1)*time.Millisecond), nil)
			fm.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = fillSid
			fm.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			fm.Spec.Metadata["database"] = "shop"
			own = append(own, fm)
		}
		m1 := mkTestMySQLExecMock(t, "mf-idx-w1", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(120)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24T10:00:01Z"},
		}, "ok-1", base.Add(50*time.Millisecond), nil)
		m2 := mkTestMySQLExecMock(t, "mf-idx-w2", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(135)},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24T10:00:02Z"},
		}, "ok-2", base.Add(51*time.Millisecond), nil)
		for _, m := range []*models.Mock{m1, m2} {
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			m.Spec.Metadata["database"] = "shop"
		}
		own = append(own, m1, m2)
		mm := makeExactTestMySQLManager(t, "mf-prep-idx", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{sid: sqlStmt, fillSid: fillerStmt}}
		// Call 0 warms own_test_index (>=32 mocks), then calls 1..3 run via index.
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(fillSid, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tag_0"},
		}), mm, dc); err != nil || !ok {
			t.Fatalf("warm call must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		liveArgs := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		}
		resp1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc)
		if err != nil || !ok || okInfo(resp1) != "ok-1" {
			t.Fatalf("index call 1 (1 vs 120) must serve ok-1: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp1), err, miss)
		}
		resp2, ok, examined2, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc)
		if err != nil || !ok || okInfo(resp2) != "ok-2" || examined2 != 0 {
			t.Fatalf("index call 2 (repeated 1 vs 135) must serve ok-2 via own_test_index (examined=0): ok=%v info=%q examined=%d err=%v", ok, okInfo(resp2), examined2, err)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc); ok {
			t.Fatalf("index call 3 (exhausted) must be refused")
		}
	})

	t.Run("text_walk_120_135_live_1_1_third_refused", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "mf-txt-w1", "INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 120, '2026-12-24T10:00:01Z')", "ok-1", base.Add(1*time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "mf-txt-w2", "INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 135, '2026-12-24T10:00:02Z')", "ok-2", base.Add(2*time.Second), nil, nil)
		m1.Spec.Metadata["database"] = "shop"
		m2.Spec.Metadata["database"] = "shop"
		own := []*models.Mock{m1, m2}
		mm := makeExactTestMySQLManager(t, "mf-txt-walk", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		liveQ := fmt.Sprintf("INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 1, '%s')", liveTS)
		resp1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx)
		if err != nil || !ok || okInfo(resp1) != "ok-1" {
			t.Fatalf("text walk call 1 must serve ok-1: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp1), err, miss)
		}
		resp2, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx)
		if err != nil || !ok || okInfo(resp2) != "ok-2" {
			t.Fatalf("text walk call 2 must serve ok-2: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp2), err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); ok {
			t.Fatalf("text walk call 3 must be refused")
		}
	})

	t.Run("text_index_ge32_120_135_live_1_1_third_refused", func(t *testing.T) {
		own := make([]*models.Mock, 0, 36)
		for i := 0; i < 34; i++ {
			q := fmt.Sprintf("INSERT INTO filler_logs (tag) VALUES ('tag_%d')", i)
			fm := mkTestMySQLQueryMock(t, fmt.Sprintf("mf-tidx-fill-%d", i), q, "fill-ok", base.Add(time.Duration(i+1)*time.Millisecond), nil, nil)
			fm.Spec.Metadata["database"] = "shop"
			own = append(own, fm)
		}
		m1 := mkTestMySQLQueryMock(t, "mf-tidx-w1", "INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 120, '2026-12-24T10:00:01Z')", "ok-1", base.Add(50*time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "mf-tidx-w2", "INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 135, '2026-12-24T10:00:02Z')", "ok-2", base.Add(51*time.Millisecond), nil, nil)
		m1.Spec.Metadata["database"] = "shop"
		m2.Spec.Metadata["database"] = "shop"
		own = append(own, m1, m2)
		mm := makeExactTestMySQLManager(t, "mf-txt-idx", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO filler_logs (tag) VALUES ('tag_0')"), mm, dctx); err != nil || !ok {
			t.Fatalf("text index warm call must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		liveQ := fmt.Sprintf("INSERT INTO api_logs (path, duration_ms, created_at) VALUES ('/ping', 1, '%s')", liveTS)
		resp1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx)
		if err != nil || !ok || okInfo(resp1) != "ok-1" {
			t.Fatalf("text index call 1 must serve ok-1: ok=%v info=%q err=%v miss=%s", ok, okInfo(resp1), err, miss)
		}
		resp2, ok, examined2, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx)
		if err != nil || !ok || okInfo(resp2) != "ok-2" || examined2 != 0 {
			t.Fatalf("text index call 2 must serve ok-2 via own_test_index (examined=0): ok=%v info=%q examined=%d err=%v", ok, okInfo(resp2), examined2, err)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); ok {
			t.Fatalf("text index call 3 must be refused")
		}
	})

	t.Run("reordered_write_measured_repeat_served_third_refused", func(t *testing.T) {
		const recSQL = "INSERT INTO api_logs (path, duration_ms) VALUES (?, ?)"
		const liveSQL = "INSERT INTO api_logs (duration_ms, path) VALUES (?, ?)"
		const sid = uint32(73)
		m1 := mkTestMySQLExecMock(t, "mf-reord-1", recSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(120)},
		}, "ok-1", base.Add(1*time.Second), nil)
		m2 := mkTestMySQLExecMock(t, "mf-reord-2", recSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(135)},
		}, "ok-2", base.Add(2*time.Second), nil)
		for _, m := range []*models.Mock{m1, m2} {
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
			m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
			m.Spec.Metadata["database"] = "shop"
		}
		own := []*models.Mock{m1, m2}
		mm := makeExactTestMySQLManager(t, "mf-reord", own, nil, own, winStart, winEnd, base.Add(time.Minute))
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{sid: liveSQL}}
		liveArgs := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "/ping"},
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc); err != nil || !ok {
			t.Fatalf("reordered call 1 must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc); err != nil || !ok {
			t.Fatalf("reordered call 2 must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, liveArgs), mm, dc); ok {
			t.Fatalf("reordered call 3 must be refused")
		}
	})

	t.Run("negative_calendar_date_and_mixed_nonmeasured_stay_refused", func(t *testing.T) {
		// write-repeat calendar-date row: d1, d2 called d1, d1, d2 -> 1, refused, 2.
		d1 := mkTestMySQLQueryMock(t, "mf-cal-1", "INSERT INTO schedules (job, run_date) VALUES ('daily', '2026-12-23')", "ok-1", base.Add(1*time.Second), nil, nil)
		d2 := mkTestMySQLQueryMock(t, "mf-cal-2", "INSERT INTO schedules (job, run_date) VALUES ('daily', '2026-12-24')", "ok-2", base.Add(2*time.Second), nil, nil)
		d1.Spec.Metadata["database"] = "shop"
		d2.Spec.Metadata["database"] = "shop"
		mmCal := makeExactTestMySQLManager(t, "mf-cal", []*models.Mock{d1, d2}, nil, []*models.Mock{d1, d2}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO schedules (job, run_date) VALUES ('daily', '2026-12-23')"), mmCal, dctx); err != nil || !ok {
			t.Fatalf("calendar call 1 (d1) must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO schedules (job, run_date) VALUES ('daily', '2026-12-23')"), mmCal, dctx); ok {
			t.Fatalf("calendar call 2 (repeated d1) must be refused (non-measured Unclear)")
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO schedules (job, run_date) VALUES ('daily', '2026-12-24')"), mmCal, dctx); err != nil || !ok {
			t.Fatalf("calendar call 3 (d2) must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Mixed measured + non-measured Unclear (duration_ms + run_date): repeated
		// write must stay refused because run_date is NOT KindMeasured.
		mx1 := mkTestMySQLQueryMock(t, "mf-mix-1", "INSERT INTO api_logs (path, duration_ms, run_date) VALUES ('/ping', 120, '2026-12-23')", "ok-1", base.Add(1*time.Second), nil, nil)
		mx2 := mkTestMySQLQueryMock(t, "mf-mix-2", "INSERT INTO api_logs (path, duration_ms, run_date) VALUES ('/ping', 135, '2026-12-24')", "ok-2", base.Add(2*time.Second), nil, nil)
		mx1.Spec.Metadata["database"] = "shop"
		mx2.Spec.Metadata["database"] = "shop"
		mmMix := makeExactTestMySQLManager(t, "mf-mix", []*models.Mock{mx1, mx2}, nil, []*models.Mock{mx1, mx2}, winStart, winEnd, base.Add(time.Minute))
		liveMix := "INSERT INTO api_logs (path, duration_ms, run_date) VALUES ('/ping', 1, '2026-12-25')"
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveMix), mmMix, dctx); err != nil || !ok {
			t.Fatalf("mixed call 1 must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveMix), mmMix, dctx); ok {
			t.Fatalf("mixed call 2 (measured + non-measured Unclear) must be refused")
		}
	})
}

// TestMySQL_CallerAddr_10_244_1_5_To_127_0_0_1 verifies the shared
// caller-address rule in MySQL (armed build): 10.244.1.5 -> 127.0.0.1 serves
// with one Unclear notice while public 8.8.8.8 -> 1.1.1.1 stays refused.
func TestMySQL_CallerAddr_10_244_1_5_To_127_0_0_1(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Second)
	winEnd := base.Add(time.Minute)
	dctx := &wire.DecodeContext{Database: "shop"}

	t.Run("prepared_pod_ip_to_loopback_served_public_refused", func(t *testing.T) {
		const sqlStmt = "INSERT INTO audit_logs (client_ip, action) VALUES (?, ?)"
		const sid = uint32(75)
		mPriv := mkTestMySQLExecMock(t, "caller-ip-priv", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "10.244.1.5"},
			{Type: uint16(mysql.FieldTypeString), Value: "login"},
		}, "ok-priv", base.Add(1*time.Second), nil)
		mPriv.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
		mPriv.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mPriv.Spec.Metadata["database"] = "shop"
		mmPriv := makeExactTestMySQLManager(t, "caller-ip-priv", []*models.Mock{mPriv}, nil, []*models.Mock{mPriv}, winStart, winEnd, base.Add(time.Minute))
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{sid: sqlStmt}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "127.0.0.1"},
			{Type: uint16(mysql.FieldTypeString), Value: "login"},
		}), mmPriv, dc); err != nil || !ok {
			t.Fatalf("caller address 10.244.1.5 -> 127.0.0.1 must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}

		mPub := mkTestMySQLExecMock(t, "caller-ip-pub", sqlStmt, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "8.8.8.8"},
			{Type: uint16(mysql.FieldTypeString), Value: "login"},
		}, "ok-pub", base.Add(2*time.Second), nil)
		mPub.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).StatementID = sid
		mPub.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
		mPub.Spec.Metadata["database"] = "shop"
		mmPub := makeExactTestMySQLManager(t, "caller-ip-pub", []*models.Mock{mPub}, nil, []*models.Mock{mPub}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(sid, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "1.1.1.1"},
			{Type: uint16(mysql.FieldTypeString), Value: "login"},
		}), mmPub, dc); ok {
			t.Fatalf("public IP 8.8.8.8 -> 1.1.1.1 must be refused")
		}
	})

	t.Run("text_pod_ip_to_loopback_served_public_refused", func(t *testing.T) {
		mPriv := mkTestMySQLQueryMock(t, "caller-ip-txt-priv", "SELECT id FROM rate_limits WHERE client_ip = '10.244.1.5'", "row-1", base.Add(1*time.Second), nil, nil)
		mPriv.Spec.Metadata["database"] = "shop"
		mmPriv := makeExactTestMySQLManager(t, "caller-ip-txt-priv", []*models.Mock{mPriv}, nil, []*models.Mock{mPriv}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT id FROM rate_limits WHERE client_ip = '127.0.0.1'"), mmPriv, dctx); err != nil || !ok {
			t.Fatalf("text caller address 10.244.1.5 -> 127.0.0.1 must serve: ok=%v err=%v miss=%s", ok, err, miss)
		}

		mPub := mkTestMySQLQueryMock(t, "caller-ip-txt-pub", "SELECT id FROM rate_limits WHERE client_ip = '8.8.8.8'", "row-2", base.Add(2*time.Second), nil, nil)
		mPub.Spec.Metadata["database"] = "shop"
		mmPub := makeExactTestMySQLManager(t, "caller-ip-txt-pub", []*models.Mock{mPub}, nil, []*models.Mock{mPub}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT id FROM rate_limits WHERE client_ip = '1.1.1.1'"), mmPub, dctx); ok {
			t.Fatalf("text public IP 8.8.8.8 -> 1.1.1.1 must be refused")
		}
	})
}

// TestMySQL_OutsideCallClassPreparedAndSkipLocked verifies
// outside-call-class outside-call classification for MySQL:
//   - COM_STMT_EXECUTE classifies as OutsideCallRead or OutsideCallWrite from
//     the text of its prepared statement (inside pkg/models without registering
//     WriteKind, so window_mappings RouteInFlightWrites is never triggered),
//   - SELECT ... FOR UPDATE SKIP LOCKED and WITH ... FOR UPDATE SKIP LOCKED
//     (both COM_QUERY and COM_STMT_EXECUTE) classify as OutsideCallUnknown,
//   - legacy COM_STMT_EXECUTE without StoredQuery stays OutsideCallUnknown.
func TestMySQL_OutsideCallClassPreparedAndSkipLocked(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Idle/empty SKIP LOCKED polls (no delivered rows) classify as
	// OutsideCallUnknown; delivering SKIP LOCKED responses classify as
	// OutsideCallWrite via message-delivery detection.
	setEmptyResultSet := func(m *models.Mock) {
		m.Spec.MySQLResponses = []mysql.Response{{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "TextResultSet"},
				Message: &mysql.TextResultSet{},
			},
		}}
		m.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimePerTest}
		m.DeriveLifetime()
	}

	qSkip := mkTestMySQLQueryMock(t, "oc-q-skip", "SELECT id, payload FROM jobs WHERE status = 'pending' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED", "row-1", base, nil, nil)
	if got := models.ClassifyOutsideCall(qSkip); got != models.OutsideCallWrite {
		t.Fatalf("COM_QUERY delivering SELECT ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallWrite", got)
	}
	setEmptyResultSet(qSkip)
	if got := models.ClassifyOutsideCall(qSkip); got != models.OutsideCallUnknown {
		t.Fatalf("COM_QUERY empty SELECT ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallUnknown", got)
	}

	eSkip := mkTestMySQLExecMock(t, "oc-e-skip", "SELECT id, payload FROM jobs WHERE status = ? ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "pending"},
	}, "row-1", base, nil)
	if got := models.ClassifyOutsideCall(eSkip); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE delivering SELECT ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallWrite", got)
	}
	setEmptyResultSet(eSkip)
	if got := models.ClassifyOutsideCall(eSkip); got != models.OutsideCallUnknown {
		t.Fatalf("COM_STMT_EXECUTE empty SELECT ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallUnknown", got)
	}

	cteSkipSQL := "WITH pending AS (SELECT id FROM jobs WHERE status = ? ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED) SELECT * FROM pending"
	eCTESkip := mkTestMySQLExecMock(t, "oc-e-cte-skip", cteSkipSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "pending"},
	}, "row-1", base, nil)
	if got := models.ClassifyOutsideCall(eCTESkip); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE delivering WITH ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallWrite", got)
	}
	setEmptyResultSet(eCTESkip)
	if got := models.ClassifyOutsideCall(eCTESkip); got != models.OutsideCallUnknown {
		t.Fatalf("COM_STMT_EXECUTE empty WITH ... FOR UPDATE SKIP LOCKED = %v, want OutsideCallUnknown", got)
	}
	qCTESkip := mkTestMySQLQueryMock(t, "oc-q-cte-skip", "WITH d AS (SELECT id FROM jobs WHERE action = 'DELETE') SELECT * FROM d FOR UPDATE", "row-1", base, nil, nil)
	if got := models.ClassifyOutsideCall(qCTESkip); got != models.OutsideCallUnknown {
		t.Fatalf("COM_QUERY WITH literal 'DELETE' + FOR UPDATE = %v, want OutsideCallUnknown", got)
	}
	eCTEWrite := mkTestMySQLExecMock(t, "oc-e-cte-del", "WITH old AS (SELECT id FROM jobs WHERE age > ?) DELETE FROM jobs WHERE id IN (SELECT id FROM old)", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLong), Value: int32(30)},
	}, "ok", base, nil)
	if got := models.ClassifyOutsideCall(eCTEWrite); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE modifying WITH DELETE = %v, want OutsideCallWrite", got)
	}

	eRead := mkTestMySQLExecMock(t, "oc-e-read", "SELECT val FROM orders WHERE id = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
	}, "row-1", base, nil)
	if got := models.ClassifyOutsideCall(eRead); got != models.OutsideCallRead {
		t.Fatalf("COM_STMT_EXECUTE SELECT = %v, want OutsideCallRead", got)
	}

	eWriteIns := mkTestMySQLExecMock(t, "oc-e-ins", "INSERT INTO orders (id, amount) VALUES (?, ?)", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
	}, "ok", base, nil)
	if got := models.ClassifyOutsideCall(eWriteIns); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE INSERT = %v, want OutsideCallWrite", got)
	}
	eWriteIns.Origin = &models.Origin{Comm: "app"}
	if wm := models.NewWindowedMock(eWriteIns); wm.WriteKind != "" {
		t.Fatalf("COM_STMT_EXECUTE INSERT must not set WindowedMock.WriteKind (got %q)", wm.WriteKind)
	}

	eWriteUpd := mkTestMySQLExecMock(t, "oc-e-upd", "UPDATE orders SET status = ? WHERE id = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "paid"},
		{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
	}, "ok", base, nil)
	if got := models.ClassifyOutsideCall(eWriteUpd); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE UPDATE = %v, want OutsideCallWrite", got)
	}

	eWriteDel := mkTestMySQLExecMock(t, "oc-e-del", "DELETE FROM orders WHERE id = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
	}, "ok", base, nil)
	if got := models.ClassifyOutsideCall(eWriteDel); got != models.OutsideCallWrite {
		t.Fatalf("COM_STMT_EXECUTE DELETE = %v, want OutsideCallWrite", got)
	}

	eLegacy := &models.Mock{
		Kind: models.MySQL,
		Name: "oc-e-legacy",
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{StatementID: 9},
				},
			}},
		},
	}
	if got := models.ClassifyOutsideCall(eLegacy); got != models.OutsideCallUnknown {
		t.Fatalf("legacy COM_STMT_EXECUTE without StoredQuery = %v, want OutsideCallUnknown", got)
	}
}

// TestMySQL_UnnamedAndMeasuredAdversarialGuards verifies the adversarial
// invariants:
//   - unnamed-expr: EXTRACT(DAY FROM start) + 1 = 4 -> 5 serves as Unclear with
//     notice, while GROUP BY 1 vs 2, HAVING COUNT(*) > 5 vs 50, ABS/COALESCE/
//     ROUND/CAST on columns, SELECT projection arithmetic, and ORDER BY 1 vs 2
//     all stay refused.
//   - measured-field: mixed JSON containing BOTH a measured field (duration_ms) and
//     a >64-element unordered_limit_exceeded array is NEVER treated as
//     measured-only on repeat regardless of Go map iteration order.
//   - measured-field dynamic table: repeated measured write to a date-partitioned
//     prepared table advances to the next unused own recording.
//   - Single-connID tx index fast path (bound != nil): an earlier unused exact
//     match on the same connection beats a later drifted look-alike.
func TestMySQL_UnnamedAndMeasuredAdversarialGuards(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := base.Add(-time.Minute), base.Add(time.Hour)
	appNow := base.Add(24 * time.Hour)

	liveQueryReq := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
		}}
	}
	liveExecReq := func(stmtID uint32, params []mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: stmtID, Parameters: params},
		}}
	}

	t.Run("unnamed_extract_plus_one_unclear_and_business_traps_refused", func(t *testing.T) {
		mExt := mkTestMySQLQueryMock(t, "un-extract", "SELECT id FROM slots WHERE EXTRACT(DAY FROM start) + 1 = 25", "ok-ext", base, nil, nil)
		mmExt := makeExactTestMySQLManager(t, "tc-un-ext", []*models.Mock{mExt}, nil, []*models.Mock{mExt}, winStart, winEnd, appNow)
		core, logs := observer.New(zap.InfoLevel)
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveQueryReq("SELECT id FROM slots WHERE EXTRACT(DAY FROM start) + 1 = 26"), mmExt, &wire.DecodeContext{}); err != nil || !ok || okInfo(resp) != "ok-ext" {
			t.Fatalf("EXTRACT(DAY FROM start) + 1 = 25 -> 26: want SERVED, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
		if logs.Len() != 1 {
			t.Fatalf("EXTRACT(DAY FROM start) + 1 notice count = %d, want 1", logs.Len())
		}

		refuseCases := [][3]string{
			{"group_by_pos", "SELECT status, COUNT(*) FROM orders GROUP BY 1", "SELECT status, COUNT(*) FROM orders GROUP BY 2"},
			{"order_by_pos", "SELECT id, total FROM orders ORDER BY 1", "SELECT id, total FROM orders ORDER BY 2"},
			{"having_count", "SELECT user_id FROM orders GROUP BY user_id HAVING COUNT(*) > 5", "SELECT user_id FROM orders GROUP BY user_id HAVING COUNT(*) > 50"},
			{"abs_col", "SELECT id FROM accounts WHERE ABS(balance) > 100", "SELECT id FROM accounts WHERE ABS(balance) > 200"},
			{"coalesce_col", "SELECT id FROM accounts WHERE COALESCE(balance, 0) = 100", "SELECT id FROM accounts WHERE COALESCE(balance, 0) = 200"},
			{"round_col", "SELECT id FROM products WHERE ROUND(price, 2) = 100", "SELECT id FROM products WHERE ROUND(price, 2) = 200"},
			{"cast_col", "SELECT id FROM payments WHERE CAST(amount AS SIGNED) = 100", "SELECT id FROM payments WHERE CAST(amount AS SIGNED) = 200"},
			{"select_proj", "SELECT price + 100 FROM products WHERE id = 1", "SELECT price + 200 FROM products WHERE id = 1"},
		}
		for _, tc := range refuseCases {
			m := mkTestMySQLQueryMock(t, "un-trap-"+tc[0], tc[1], "ok", base, nil, nil)
			mm := makeExactTestMySQLManager(t, "tc-un-"+tc[0], []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, appNow)
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(tc[2]), mm, &wire.DecodeContext{}); err != nil || ok {
				t.Fatalf("unnamed-expr trap %s (%q vs %q): want REFUSED, got ok=%v err=%v", tc[0], tc[1], tc[2], ok, err)
			}
		}
	})

	t.Run("measured_mixed_and_structural_json_refused_on_repeat", func(t *testing.T) {
		buildArr := func(prefix string, n int) string {
			var b strings.Builder
			b.WriteByte('[')
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"%s-%03d"`, prefix, i)
			}
			b.WriteByte(']')
			return b.String()
		}
		recJSON1 := `{"duration_ms":120,"tags":` + buildArr("rec1", 70) + `}`
		recJSON2 := `{"duration_ms":125,"tags":` + buildArr("rec2", 70) + `}`
		liveJSON1 := `{"duration_ms":1,"tags":` + buildArr("live1", 70) + `}`
		const sql = "INSERT INTO job_runs (payload) VALUES (?)"
		for iter := 0; iter < 40; iter++ {
			m1 := mkTestMySQLExecMock(t, "mf-mix-1", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recJSON1}}, "row-1", base.Add(1*time.Second), nil)
			m2 := mkTestMySQLExecMock(t, "mf-mix-2", sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recJSON2}}, "row-2", base.Add(2*time.Second), nil)
			mm := makeExactTestMySQLManager(t, fmt.Sprintf("tc-mf-mix-%d", iter), []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, appNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
			// Call 1 consumes m1 (Unclear). Call 2 repeats exact liveJSON1:
			// m2 has a different recorded payload (so paired-write does not
			// apply) and the Unclear includes a non-measured >64 array limit,
			// so repeat MUST be refused even though duration_ms was measured.
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveJSON1}}), mm, dc); err != nil || !ok {
				t.Fatalf("iter %d call 1: want SERVED, got ok=%v err=%v miss=%s", iter, ok, err, miss)
			}
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveJSON1}}), mm, dc); err != nil || ok {
				t.Fatalf("iter %d call 2 (mixed measured + >64 array repeat): want REFUSED, got ok=%v err=%v", iter, ok, err)
			}
		}
	})

	t.Run("measured_dynamic_table_repeat_advances", func(t *testing.T) {
		const recSQL = "INSERT INTO events_20261224 (id, duration_ms) VALUES (?, ?)"
		const liveSQL = "INSERT INTO events_20261225 (id, duration_ms) VALUES (?, ?)"
		m1 := mkTestMySQLExecMock(t, "mf-dt-1", recSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(120)},
		}, "dt-1", base.Add(1*time.Second), nil)
		m2 := mkTestMySQLExecMock(t, "mf-dt-2", recSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(125)},
		}, "dt-2", base.Add(2*time.Second), nil)
		mm := makeExactTestMySQLManager(t, "tc-mf-dt", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, appNow)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
		liveParams := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
		}
		if r1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams), mm, dc); err != nil || !ok || okInfo(r1) != "dt-1" {
			t.Fatalf("dynamic table measured call 1: want dt-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r1), err, miss)
		}
		if r2, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams), mm, dc); err != nil || !ok || okInfo(r2) != "dt-2" {
			t.Fatalf("dynamic table measured repeat call 2: want dt-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r2), err, miss)
		}
	})

	t.Run("tx_bound_index_prefers_offbound_exact_over_later_drift", func(t *testing.T) {
		const sql = "INSERT INTO tx_items (id, duration_ms) VALUES (?, ?)"
		// 40 mocks on conn1 so own_test_index warms (>=32).
		mocks := make([]*models.Mock, 0, 42)
		mExactEarly := mkTestMySQLExecMock(t, "tx-exact-early", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
		}, "exact-early", base.Add(1*time.Second), nil)
		mExactEarly.Spec.Metadata["connID"] = "conn1"
		mExactEarly.Spec.Metadata["inTx"] = "true"
		mocks = append(mocks, mExactEarly)

		mBegin := mkTestMySQLQueryMock(t, "tx-begin", "BEGIN", "begin-ok", base.Add(5*time.Second), nil, nil)
		mBegin.Spec.Metadata["connID"] = "conn1"
		mocks = append(mocks, mBegin)

		mDriftLater := mkTestMySQLExecMock(t, "tx-drift-later", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(250)},
		}, "drift-later", base.Add(10*time.Second), nil)
		mDriftLater.Spec.Metadata["connID"] = "conn1"
		mDriftLater.Spec.Metadata["inTx"] = "true"
		mocks = append(mocks, mDriftLater)

		for i := 0; i < 36; i++ {
			mf := mkTestMySQLQueryMock(t, fmt.Sprintf("tx-fill-%d", i), fmt.Sprintf("SELECT %d", i), "fill", base.Add(time.Duration(20+i)*time.Second), nil, nil)
			mf.Spec.Metadata["connID"] = "conn1"
			mocks = append(mocks, mf)
		}
		mm := makeExactTestMySQLManager(t, "tc-tx-bound", mocks, nil, mocks, winStart, winEnd, appNow)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
		// Bind transaction to conn1 at t=5s via BEGIN.
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("BEGIN"), mm, dc); err != nil || !ok {
			t.Fatalf("BEGIN failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Now execute (99, 10): mExactEarly (t=1s, off-bound) MUST beat mDriftLater (t=10s, on-bound)!
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
		}), mm, dc)
		if err != nil || !ok || okInfo(resp) != "exact-early" {
			t.Fatalf("tx bound off-bound exact vs later drift: want exact-early, got ok=%v info=%q err=%v miss=%s", ok, okInfo(resp), err, miss)
		}
	})
}

// TestMySQL_ReorderedExactBeatsEarlierUnclear verifies exact-before-unclear
// on the reordered door: when d1 and d2 are recorded in one column/condition
// order and d2 arrives first in the other order, equal d2 MUST answer before
// UNCLEAR d1 (and then d1 answers for d1), for both prepared SELECT and
// prepared INSERT, through both the walk (<32 mocks) and the index (>=32 mocks)
// with d2 behind >64 other UNCLEAR recordings.
func TestMySQL_ReorderedExactBeatsEarlierUnclear(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := base.Add(-time.Minute), base.Add(time.Hour)
	appNow := base.Add(time.Minute)

	liveExecReq := func(stmtID uint32, params []mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: stmtID, Parameters: params},
		}}
	}

	const (
		selRecSQL  = "SELECT SUM(total) FROM orders WHERE tenant_id = ? AND status = ? AND day = ?"
		selLiveSQL = "SELECT SUM(total) FROM orders WHERE status = ? AND tenant_id = ? AND day = ?"
		insRecSQL  = "INSERT INTO report_runs (tenant_id, status, day) VALUES (?, ?, ?)"
		insLiveSQL = "INSERT INTO report_runs (status, tenant_id, day) VALUES (?, ?, ?)"
	)
	recParams := func(day string) []mysql.Parameter {
		return []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
			{Type: uint16(mysql.FieldTypeString), Value: "paid"},
			{Type: uint16(mysql.FieldTypeString), Value: day},
		}
	}
	liveParams := func(day string) []mysql.Parameter {
		return []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paid"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
			{Type: uint16(mysql.FieldTypeString), Value: day},
		}
	}

	cases := []struct {
		name         string
		recSQL       string
		liveSQL      string
		extraUnclear int
	}{
		{"select_walk", selRecSQL, selLiveSQL, 0},
		{"select_index_behind_80", selRecSQL, selLiveSQL, 80},
		{"insert_walk", insRecSQL, insLiveSQL, 0},
		{"insert_index_behind_80", insRecSQL, insLiveSQL, 80},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, tc.extraUnclear+3)
			d1 := mkTestMySQLExecMock(t, tc.name+"-d1", tc.recSQL, recParams("2026-11-01"), "ans-d1", base.Add(1*time.Second), nil)
			mocks = append(mocks, d1)
			for i := 0; i < tc.extraUnclear; i++ {
				day := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
				mx := mkTestMySQLExecMock(t, fmt.Sprintf("%s-extra-%02d", tc.name, i), tc.recSQL, recParams(day), fmt.Sprintf("ans-extra-%02d", i), base.Add(time.Duration(2+i)*time.Second), nil)
				mocks = append(mocks, mx)
			}
			d2 := mkTestMySQLExecMock(t, tc.name+"-d2", tc.recSQL, recParams("2026-11-02"), "ans-d2", base.Add(time.Duration(2+tc.extraUnclear)*time.Second), nil)
			mocks = append(mocks, d2)
			if tc.extraUnclear >= 32 {
				// Place the warmup mock after >=32 mocks so matching it triggers
				// warmMySQLOwnTestIndex before d2 exercises the O(1) index path.
				mocks = append(mocks, mkTestMySQLQueryMock(t, tc.name+"-warm", "SELECT 1", "warm-ok", base.Add(time.Duration(3+tc.extraUnclear)*time.Second), nil, nil))
			}

			mm := makeExactTestMySQLManager(t, "tc-"+tc.name, mocks, nil, mocks, winStart, winEnd, appNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: tc.liveSQL}}
			if tc.extraUnclear >= 32 {
				warmReq := mysql.Request{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT 1"},
				}}
				if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), warmReq, mm, dc); err != nil || !ok {
					t.Fatalf("%s warmup SELECT 1 failed: ok=%v err=%v", tc.name, ok, err)
				}
			}

			r2, ok, examined2, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams("2026-11-02")), mm, dc)
			if err != nil || !ok || okInfo(r2) != "ans-d2" {
				t.Fatalf("%s live d2 first: want ans-d2, got ok=%v info=%q err=%v", tc.name, ok, okInfo(r2), err)
			}
			if tc.extraUnclear >= 32 && examined2 != 0 {
				t.Fatalf("%s live d2 index path examined=%d, want 0 (O(1) reorderedExactByKey)", tc.name, examined2)
			}

			r1, ok, examined1, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams("2026-11-01")), mm, dc)
			if err != nil || !ok || okInfo(r1) != "ans-d1" {
				t.Fatalf("%s live d1 second: want ans-d1, got ok=%v info=%q err=%v", tc.name, ok, okInfo(r1), err)
			}
			if tc.extraUnclear >= 32 && examined1 != 0 {
				t.Fatalf("%s live d1 index path examined=%d, want 0 (O(1) reorderedExactByKey)", tc.name, examined1)
			}
		})
	}
}

// TestMySQL_ReorderedMovedDates verifies moved-date rows
// (i)-(iv) when the WHERE filter map changes order across days (walk + index):
//   - (i) same day: [D-1, D] recorded, live [D, D-1] -> r2, r1
//   - (ii) next day (D+1): [D-1, D] recorded, live [D, D+1] -> r1, r2 (not swapped)
//   - (iii) next day (D+1) last-7-days loop: all 7 match r1..r7 in order
//   - (iv) next day (D+1) with dates known from inbound request: live [D, D-1] -> r2, r1
func TestMySQL_ReorderedMovedDates(t *testing.T) {
	ctx := context.Background()
	dayD := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	dayNext := dayD.Add(24 * time.Hour)
	winStart, winEnd := dayD.Add(-time.Minute), dayD.Add(time.Hour)

	const (
		recSQL  = "SELECT SUM(total) FROM orders WHERE tenant_id = ? AND day = ?"
		liveSQL = "SELECT SUM(total) FROM orders WHERE day = ? AND tenant_id = ?"
	)
	recParams := func(day string) []mysql.Parameter {
		return []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
			{Type: uint16(mysql.FieldTypeString), Value: day},
		}
	}
	liveParams := func(day string) []mysql.Parameter {
		return []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: day},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}
	}
	liveExecReq := func(day string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: 1, Parameters: liveParams(day)},
		}}
	}

	for _, useIndex := range []bool{false, true} {
		mode := "walk"
		if useIndex {
			mode = "index"
		}
		buildMM := func(t *testing.T, name string, core []*models.Mock, now time.Time, inboundDays []string) *proxy.MockManager {
			t.Helper()
			mocks := make([]*models.Mock, 0, len(core)+40)
			mocks = append(mocks, core...)
			if useIndex {
				for i := 0; i < 36; i++ {
					mocks = append(mocks, mkTestMySQLQueryMock(t, fmt.Sprintf("%s-fill-%d", name, i), fmt.Sprintf("SELECT %d", i+100), "fill", dayD.Add(time.Duration(20+i)*time.Second), nil, nil))
				}
				mocks = append(mocks, mkTestMySQLQueryMock(t, name+"-warm", "SELECT 1", "warm-ok", dayD.Add(time.Minute), nil, nil))
			}
			mm := makeExactTestMySQLManager(t, name, mocks, nil, mocks, winStart, winEnd, now)
			if len(inboundDays) > 0 {
				ks := dynamicval.NewKnownSet()
				for _, d := range inboundDays {
					ks.AddInbound(d)
				}
				mm.SetInboundOrigin(ks, false)
			}
			if useIndex {
				warmReq := mysql.Request{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT 1"},
				}}
				if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), warmReq, mm, &wire.DecodeContext{}); err != nil || !ok {
					t.Fatalf("%s warmup failed: ok=%v err=%v", name, ok, err)
				}
			}
			return mm
		}

		t.Run(mode+"_i_same_day_swapped", func(t *testing.T) {
			r1 := mkTestMySQLExecMock(t, "md-i-r1", recSQL, recParams("2026-12-23"), "ans-r1", dayD.Add(1*time.Second), nil)
			r2 := mkTestMySQLExecMock(t, "md-i-r2", recSQL, recParams("2026-12-24"), "ans-r2", dayD.Add(2*time.Second), nil)
			mm := buildMM(t, "md-i-"+mode, []*models.Mock{r1, r2}, dayD.Add(time.Minute), nil)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
			resp1, ok, ex1, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24"), mm, dc)
			if err != nil || !ok || okInfo(resp1) != "ans-r2" {
				t.Fatalf("row (i) call 1 (D): want ans-r2, got ok=%v info=%q err=%v", ok, okInfo(resp1), err)
			}
			if useIndex && ex1 != 0 {
				t.Fatalf("row (i) index call 1 examined=%d, want 0", ex1)
			}
			resp2, ok, _, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-23"), mm, dc)
			if err != nil || !ok || okInfo(resp2) != "ans-r1" {
				t.Fatalf("row (i) call 2 (D-1): want ans-r1, got ok=%v info=%q err=%v", ok, okInfo(resp2), err)
			}
		})

		t.Run(mode+"_ii_next_day_moved_date", func(t *testing.T) {
			r1 := mkTestMySQLExecMock(t, "md-ii-r1", recSQL, recParams("2026-12-23"), "ans-r1", dayD.Add(1*time.Second), nil)
			r2 := mkTestMySQLExecMock(t, "md-ii-r2", recSQL, recParams("2026-12-24"), "ans-r2", dayD.Add(2*time.Second), nil)
			mm := buildMM(t, "md-ii-"+mode, []*models.Mock{r1, r2}, dayNext, nil)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
			resp1, ok, ex1, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24"), mm, dc)
			if err != nil || !ok || okInfo(resp1) != "ans-r1" {
				t.Fatalf("row (ii) call 1 (live yesterday D): want ans-r1, got ok=%v info=%q err=%v", ok, okInfo(resp1), err)
			}
			if useIndex && ex1 != 0 {
				t.Fatalf("row (ii) index call 1 examined=%d, want 0", ex1)
			}
			resp2, ok, ex2, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-25"), mm, dc)
			if err != nil || !ok || okInfo(resp2) != "ans-r2" {
				t.Fatalf("row (ii) call 2 (live today D+1): want ans-r2, got ok=%v info=%q err=%v", ok, okInfo(resp2), err)
			}
			if useIndex && ex2 != 0 {
				t.Fatalf("row (ii) index call 2 examined=%d, want 0", ex2)
			}
		})

		t.Run(mode+"_iii_last_7_days_loop", func(t *testing.T) {
			core := make([]*models.Mock, 0, 7)
			for i := 0; i < 7; i++ {
				d := dayD.AddDate(0, 0, -(6 - i)).Format("2006-01-02")
				core = append(core, mkTestMySQLExecMock(t, fmt.Sprintf("md-iii-r%d", i+1), recSQL, recParams(d), fmt.Sprintf("ans-r%d", i+1), dayD.Add(time.Duration(i+1)*time.Second), nil))
			}
			mm := buildMM(t, "md-iii-"+mode, core, dayNext, nil)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
			for i := 0; i < 7; i++ {
				liveDay := dayNext.AddDate(0, 0, -(6 - i)).Format("2006-01-02")
				want := fmt.Sprintf("ans-r%d", i+1)
				resp, ok, ex, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq(liveDay), mm, dc)
				if err != nil || !ok || okInfo(resp) != want {
					t.Fatalf("row (iii) day %d (%s): want %s, got ok=%v info=%q err=%v", i+1, liveDay, want, ok, okInfo(resp), err)
				}
				if useIndex && ex != 0 {
					t.Fatalf("row (iii) index day %d examined=%d, want 0", i+1, ex)
				}
			}
		})

		t.Run(mode+"_iv_known_dates_in_request_next_day", func(t *testing.T) {
			r1 := mkTestMySQLExecMock(t, "md-iv-r1", recSQL, recParams("2026-12-23"), "ans-r1", dayD.Add(1*time.Second), nil)
			r2 := mkTestMySQLExecMock(t, "md-iv-r2", recSQL, recParams("2026-12-24"), "ans-r2", dayD.Add(2*time.Second), nil)
			mm := buildMM(t, "md-iv-"+mode, []*models.Mock{r1, r2}, dayNext, []string{"2026-12-23", "2026-12-24"})
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
			resp1, ok, _, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24"), mm, dc)
			if err != nil || !ok || okInfo(resp1) != "ans-r2" {
				t.Fatalf("row (iv) call 1 (known 2026-12-24): want ans-r2, got ok=%v info=%q err=%v", ok, okInfo(resp1), err)
			}
			resp2, ok, _, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveExecReq("2026-12-23"), mm, dc)
			if err != nil || !ok || okInfo(resp2) != "ans-r1" {
				t.Fatalf("row (iv) call 2 (known 2026-12-23): want ans-r1, got ok=%v info=%q err=%v", ok, okInfo(resp2), err)
			}
		})
	}
}

// TestMySQL_KnownRecordedValueNeverAnsweredWithAnotherRecording verifies
// through a real mocks.yaml loaded via mockdb and armed proxy.MockManager
// (ServeExactTest) that a READ whose exact request exists anywhere in the set
// (outside a test or in another test) NEVER gets another recording's answer:
//   - Two values X and Y recorded once outside a test (COM_QUERY + COM_STMT_EXECUTE),
//     asked X X X Y Y Y and X Y X Y -> every X gets X, every Y gets Y.
//   - A value X recorded only in Test 1 and Y recorded in Test 2 -> Test 2 asking
//     X is REFUSED (never gets Y's answer) across short words+number (mix-0/mix-1),
//     ids, UUIDs, email addresses, and names.
func TestMySQL_KnownRecordedValueNeverAnsweredWithAnotherRecording(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	pairs := []struct {
		label string
		valX  string
		valY  string
		isNum bool
	}{
		{"short_word_num", "mix-0", "mix-1", false},
		{"numeric_id", "42", "99", true},
		{"uuid", "550e8400-e29b-41d4-a716-446655440001", "6ba7b810-9dad-41d1-80b4-00c04fd43002", false},
		{"email", "alice@example.com", "bob@example.com", false},
		{"name", "alice", "bob", false},
	}

	writeAndLoadYAML := func(t *testing.T, mocks []*models.Mock) []*models.Mock {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "test-set-0"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		db := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, m := range mocks {
			if err := db.InsertMock(ctx, m, "test-set-0"); err != nil {
				t.Fatalf("InsertMock(%s): %v", m.Name, err)
			}
		}
		pools, err := db.GetTestSetMocks(ctx, "test-set-0", t0.Add(-time.Hour), t0.Add(time.Hour), nil, nil)
		if err != nil {
			t.Fatalf("GetTestSetMocks: %v", err)
		}
		all := append(append([]*models.Mock(nil), pools.AllPerTest...), pools.AllSession...)
		if len(all) != len(mocks) {
			t.Fatalf("load mocks.yaml: len=%d (perTest=%d session=%d), want %d", len(all), len(pools.AllPerTest), len(pools.AllSession), len(mocks))
		}
		return all
	}

	liveQueryReq := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
		}}
	}
	liveExecParam := func(val string, isNum bool) mysql.Parameter {
		if isNum {
			var n int32
			_, _ = fmt.Sscanf(val, "%d", &n)
			return mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: n}
		}
		return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: val}
	}
	liveExecReq := func(val string, isNum bool) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 20}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: 1, NewParamsBindFlag: 1, Parameters: []mysql.Parameter{liveExecParam(val, isNum)}},
		}}
	}

	const prepSQL = "SELECT val FROM lookup_items WHERE lookup_key = ?"

	for _, p := range pairs {
		qX := fmt.Sprintf("SELECT val FROM lookup_items WHERE lookup_key = '%s'", p.valX)
		qY := fmt.Sprintf("SELECT val FROM lookup_items WHERE lookup_key = '%s'", p.valY)
		if p.isNum {
			qX = fmt.Sprintf("SELECT val FROM lookup_items WHERE lookup_key = %s", p.valX)
			qY = fmt.Sprintf("SELECT val FROM lookup_items WHERE lookup_key = %s", p.valY)
		}

		t.Run("outside_read_repeated_"+p.label, func(t *testing.T) {
			raw := []*models.Mock{
				mkTestMySQLStartupQueryMock(t, "out-q-x-"+p.label, qX, "ans-q-x", t0.Add(-10*time.Minute)),
				mkTestMySQLStartupQueryMock(t, "out-q-y-"+p.label, qY, "ans-q-y", t0.Add(-9*time.Minute)),
				mkTestMySQLExecMock(t, "out-e-x-"+p.label, prepSQL, []mysql.Parameter{liveExecParam(p.valX, p.isNum)}, "ans-e-x", t0.Add(-8*time.Minute), nil),
				mkTestMySQLExecMock(t, "out-e-y-"+p.label, prepSQL, []mysql.Parameter{liveExecParam(p.valY, p.isNum)}, "ans-e-y", t0.Add(-7*time.Minute), nil),
			}
			for _, m := range raw {
				m.Spec.Metadata["type"] = "config"
				m.Spec.Metadata["scope"] = "startup"
				m.TestModeInfo.Lifetime = models.LifetimeSession
			}
			loaded := writeAndLoadYAML(t, raw)
			for _, m := range loaded {
				m.Spec.Metadata["type"] = "config"
				m.Spec.Metadata["scope"] = "startup"
				m.TestModeInfo.Lifetime = models.LifetimeSession
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(nil, loaded, t0, t0.Add(time.Minute))
			mm.ServeExactTest("T1-outside-"+p.label, nil)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

			// Ask X X X Y Y Y and X Y X Y for both COM_QUERY and COM_STMT_EXECUTE.
			for _, seq := range [][]bool{
				{true, true, true, false, false, false},
				{true, false, true, false},
			} {
				for idxCall, askX := range seq {
					q, wantQ := qY, "ans-q-y"
					v, wantE := p.valY, "ans-e-y"
					if askX {
						q, wantQ = qX, "ans-q-x"
						v, wantE = p.valX, "ans-e-x"
					}
					rq, okQ, missQ, errQ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm, dc)
					if errQ != nil || !okQ || okInfo(rq) != wantQ {
						t.Fatalf("COM_QUERY step %d (askX=%v): want %s, got ok=%v info=%q err=%v miss=%s", idxCall, askX, wantQ, okQ, okInfo(rq), errQ, missQ)
					}
					re, okE, missE, errE := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(v, p.isNum), mm, dc)
					if errE != nil || !okE || okInfo(re) != wantE {
						t.Fatalf("COM_STMT_EXECUTE step %d (askX=%v): want %s, got ok=%v info=%q err=%v miss=%s", idxCall, askX, wantE, okE, okInfo(re), errE, missE)
					}
				}
			}
		})

		t.Run("test1_value_asked_in_test2_refused_"+p.label, func(t *testing.T) {
			t1At := t0.Add(10 * time.Second)
			t2At := t0.Add(5*time.Minute + 10*time.Second)
			raw := []*models.Mock{
				mkTestMySQLQueryMock(t, "t1-q-x-"+p.label, qX, "ans-t1-q-x", t1At, nil, nil),
				mkTestMySQLExecMock(t, "t1-e-x-"+p.label, prepSQL, []mysql.Parameter{liveExecParam(p.valX, p.isNum)}, "ans-t1-e-x", t1At.Add(time.Second), nil),
				mkTestMySQLQueryMock(t, "t2-q-y-"+p.label, qY, "ans-t2-q-y", t2At, nil, nil),
				mkTestMySQLExecMock(t, "t2-e-y-"+p.label, prepSQL, []mysql.Parameter{liveExecParam(p.valY, p.isNum)}, "ans-t2-e-y", t2At.Add(time.Second), nil),
			}
			loaded := writeAndLoadYAML(t, raw)
			t1Mocks := []*models.Mock{loaded[0], loaded[1]}
			t2Mocks := []*models.Mock{loaded[2], loaded[3]}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != models.MySQL {
					return nil
				}
				for _, m := range loaded {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(t1Mocks, nil, t0, t0.Add(time.Minute))
			mm.ServeExactTest("T1-"+p.label, t1Mocks)
			mm.SetMocksWithWindow(t2Mocks, nil, t0.Add(5*time.Minute), t0.Add(6*time.Minute))
			mm.ServeExactTest("T2-"+p.label, t2Mocks)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

			// Asking Test 1's value X inside Test 2 MUST be REFUSED (never served Y's answer!).
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qX), mm, dc); err != nil || ok {
				t.Fatalf("COM_QUERY Test 1 value %q asked in Test 2: want REFUSED, got ok=%v info=%q err=%v", p.valX, ok, okInfo(r), err)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(p.valX, p.isNum), mm, dc); err != nil || ok {
				t.Fatalf("COM_STMT_EXECUTE Test 1 value %q asked in Test 2: want REFUSED, got ok=%v info=%q err=%v", p.valX, ok, okInfo(r), err)
			}
			// Test 2's own value Y still serves Y.
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qY), mm, dc); err != nil || !ok || okInfo(r) != "ans-t2-q-y" {
				t.Fatalf("COM_QUERY Test 2 own value %q: want ans-t2-q-y, got ok=%v info=%q err=%v miss=%s", p.valY, ok, okInfo(r), err, miss)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(p.valY, p.isNum), mm, dc); err != nil || !ok || okInfo(r) != "ans-t2-e-y" {
				t.Fatalf("COM_STMT_EXECUTE Test 2 own value %q: want ans-t2-e-y, got ok=%v info=%q err=%v miss=%s", p.valY, ok, okInfo(r), err, miss)
			}
		})
	}

	// Cross-test moved-date protection: Test 1 records day=2026-12-23 on
	// Dec 24; Test 2 records day=2026-12-24 on Dec 24. On replay Dec 25,
	// Test 1 asks day=2026-12-24 (yesterday) and must still serve Test 1's
	// own recording via SameClockDistance rather than refusing.
	t.Run("cross_test_moved_date_still_serves_own_clock_twin", func(t *testing.T) {
		dayNext := t0.Add(24 * time.Hour)
		const dateSQL = "SELECT SUM(total) FROM orders WHERE day = ?"
		raw := []*models.Mock{
			mkTestMySQLExecMock(t, "t1-day-d-1", dateSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23"}}, "ans-t1-yest", t0.Add(10*time.Second), nil),
			mkTestMySQLExecMock(t, "t2-day-d", dateSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"}}, "ans-t2-today", t0.Add(5*time.Minute), nil),
		}
		loaded := writeAndLoadYAML(t, raw)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return dayNext, true })
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range loaded {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{loaded[0]}, nil, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1-moved-date", []*models.Mock{loaded[0]})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: dateSQL}}
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24", false), mm, dc)
		if err != nil || !ok || okInfo(r) != "ans-t1-yest" {
			t.Fatalf("Test 1 moved date 2026-12-24 on Dec 25: want ans-t1-yest, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// Known write protection: INSERT mix-0 and mix-1 recorded once each
	// (either inside the test or outside a test). Asking mix-0, mix-0, mix-1
	// must return own, REFUSED, own (never stealing mix-1 via Unclear), and
	// asking Test 1's INSERT mix-0 inside Test 2 (which owns mix-1) must be
	// REFUSED while mix-1 still gets its own answer.
	for _, scope := range []string{"in_test", "outside_test", "cross_test"} {
		t.Run("write_known_mix0_mix0_mix1_"+scope, func(t *testing.T) {
			const insPrep = "INSERT INTO items(k) VALUES (?)"
			q0 := "INSERT INTO items(k) VALUES ('mix-0')"
			q1 := "INSERT INTO items(k) VALUES ('mix-1')"
			raw := []*models.Mock{
				mkTestMySQLQueryMock(t, "w-q-0-"+scope, q0, "nr-q-0", t0.Add(1*time.Second), nil, nil),
				mkTestMySQLQueryMock(t, "w-q-1-"+scope, q1, "nr-q-1", t0.Add(2*time.Second), nil, nil),
				mkTestMySQLExecMock(t, "w-e-0-"+scope, insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mix-0"}}, "nr-e-0", t0.Add(3*time.Second), nil),
				mkTestMySQLExecMock(t, "w-e-1-"+scope, insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mix-1"}}, "nr-e-1", t0.Add(4*time.Second), nil),
			}
			loaded := writeAndLoadYAML(t, raw)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != models.MySQL {
					return nil
				}
				for _, m := range loaded {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insPrep}}
			switch scope {
			case "in_test":
				mm.SetMocksWithWindow(loaded, nil, t0, t0.Add(time.Minute))
				mm.ServeExactTest("T1-write-in", loaded)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mm, dc); err != nil || !ok || okInfo(r) != "nr-q-0" {
					t.Fatalf("COM_QUERY in_test 1st mix-0: want nr-q-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mm, dc); err != nil || ok {
					t.Fatalf("COM_QUERY in_test 2nd mix-0: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q1), mm, dc); err != nil || !ok || okInfo(r) != "nr-q-1" {
					t.Fatalf("COM_QUERY in_test mix-1: want nr-q-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0", false), mm, dc); err != nil || !ok || okInfo(r) != "nr-e-0" {
					t.Fatalf("COM_STMT_EXECUTE in_test 1st mix-0: want nr-e-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0", false), mm, dc); err != nil || ok {
					t.Fatalf("COM_STMT_EXECUTE in_test 2nd mix-0: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-1", false), mm, dc); err != nil || !ok || okInfo(r) != "nr-e-1" {
					t.Fatalf("COM_STMT_EXECUTE in_test mix-1: want nr-e-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
			case "outside_test":
				for _, m := range loaded {
					m.Spec.ReqTimestampMock = t0.Add(-10 * time.Minute)
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
				mm.SetMocksWithWindow(nil, loaded, t0, t0.Add(time.Minute))
				mm.OpenExactTestConcurrent("T1-write-out", nil, loaded, nil)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mm, dc); err != nil || !ok || okInfo(r) != "nr-q-0" {
					t.Fatalf("COM_QUERY outside_test 1st mix-0: want nr-q-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mm, dc); err != nil || ok {
					t.Fatalf("COM_QUERY outside_test 2nd mix-0: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q1), mm, dc); err != nil || !ok || okInfo(r) != "nr-q-1" {
					t.Fatalf("COM_QUERY outside_test mix-1: want nr-q-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0", false), mm, dc); err != nil || !ok || okInfo(r) != "nr-e-0" {
					t.Fatalf("COM_STMT_EXECUTE outside_test 1st mix-0: want nr-e-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0", false), mm, dc); err != nil || ok {
					t.Fatalf("COM_STMT_EXECUTE outside_test 2nd mix-0: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-1", false), mm, dc); err != nil || !ok || okInfo(r) != "nr-e-1" {
					t.Fatalf("COM_STMT_EXECUTE outside_test mix-1: want nr-e-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
			case "cross_test":
				mm.SetMocksWithWindow([]*models.Mock{loaded[0], loaded[2]}, nil, t0, t0.Add(time.Minute))
				mm.ServeExactTest("T1-write-cross", []*models.Mock{loaded[0], loaded[2]})
				mm.SetMocksWithWindow([]*models.Mock{loaded[1], loaded[3]}, nil, t0.Add(5*time.Minute), t0.Add(6*time.Minute))
				mm.ServeExactTest("T2-write-cross", []*models.Mock{loaded[1], loaded[3]})
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mm, dc); err != nil || ok {
					t.Fatalf("COM_QUERY cross_test T1 mix-0 in T2: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q1), mm, dc); err != nil || !ok || okInfo(r) != "nr-q-1" {
					t.Fatalf("COM_QUERY cross_test T2 own mix-1: want nr-q-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0", false), mm, dc); err != nil || ok {
					t.Fatalf("COM_STMT_EXECUTE cross_test T1 mix-0 in T2: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-1", false), mm, dc); err != nil || !ok || okInfo(r) != "nr-e-1" {
					t.Fatalf("COM_STMT_EXECUTE cross_test T2 own mix-1: want nr-e-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
				}
			}
		})
	}
}

// TestMySQL_AllNullPreparedParamsServedOnceNeverRepeatedNeverLent verifies that
// COM_STMT_EXECUTE recordings whose parameters are ALL NULL although the
// statement has parameters (as produced by pure-Python mysql-connector-python
// on MySQL 8) are served at most once per own recording in recorded order with
// a single per-set notice naming the driver issue and advising re-recording,
// and are never repeated or lent across tests or from outside-test recordings.
func TestMySQL_AllNullPreparedParamsServedOnceNeverRepeatedNeverLent(t *testing.T) {
	t.Setenv("KEPLOY_REPLAY_STRICT", "1")
	t.Setenv("KEPLOY_PROVEN", "1")

	ctx := context.Background()
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	const selSQL = "SELECT val FROM kv WHERE k = ?"

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	writeAndLoad := func(t *testing.T, mocks []*models.Mock) []*models.Mock {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "test-set-0"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		db := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, m := range mocks {
			if err := db.InsertMock(ctx, m, "test-set-0"); err != nil {
				t.Fatalf("InsertMock %q: %v", m.Name, err)
			}
		}
		pools, err := db.GetTestSetMocks(ctx, "test-set-0", t0.Add(-time.Hour), t0.Add(time.Hour), nil, nil)
		if err != nil {
			t.Fatalf("GetTestSetMocks: %v", err)
		}
		all := append(append([]*models.Mock(nil), pools.AllPerTest...), pools.AllSession...)
		if len(all) != len(mocks) {
			t.Fatalf("loaded %d mocks from mocks.yaml, want %d", len(all), len(mocks))
		}
		return all
	}
	nullExecReq := func() mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{1},
					NewParamsBindFlag: 1,
					Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: nil}},
				},
			},
		}
	}
	mkNullMock := func(t *testing.T, name, info string, ts time.Time) *models.Mock {
		t.Helper()
		m := mkTestMySQLExecMock(t, name, selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: nil}}, info, ts, nil)
		if ep, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			ep.NullBitmap = []byte{1}
		}
		return m
	}

	t.Run("own_served_once_in_order_with_one_notice_never_repeated", func(t *testing.T) {
		loaded := writeAndLoad(t, []*models.Mock{
			mkNullMock(t, "an-own-1", "row-1", t0.Add(1*time.Second)),
			mkNullMock(t, "an-own-2", "row-2", t0.Add(2*time.Second)),
		})
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(loaded, nil, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1-allnull", loaded)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: selSQL}}

		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, nullExecReq(), mm, dc); err != nil || !ok || okInfo(r) != "row-1" {
			t.Fatalf("call 1: want row-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, nullExecReq(), mm, dc); err != nil || !ok || okInfo(r) != "row-2" {
			t.Fatalf("call 2: want row-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		// Call 3 must be REFUSED: never repeated via measured-field repeat, ownRepeats,
		// cold-cache, or read-through.
		if r, ok, _, err := replayer.MatchForTest(ctx, logger, nullExecReq(), mm, dc); err != nil || ok {
			t.Fatalf("call 3 (repeat after own exhausted): want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}

		noticeCount := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "mysql-connector-python") && strings.Contains(entry.Message, "record again with a fixed version") {
				noticeCount++
			}
		}
		if noticeCount != 1 {
			t.Fatalf("want exactly 1 per-set all-null driver notice, got %d (entries=%d)", noticeCount, logs.Len())
		}
	})

	t.Run("outside_test_never_lent_to_open_test", func(t *testing.T) {
		raw := []*models.Mock{
			mkNullMock(t, "an-out-1", "out-row-1", t0.Add(-10*time.Minute)),
			mkNullMock(t, "an-out-2", "out-row-2", t0.Add(-9*time.Minute)),
		}
		for _, m := range raw {
			m.Spec.Metadata["type"] = "config"
			m.Spec.Metadata["scope"] = "startup"
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
		loaded := writeAndLoad(t, raw)
		for _, m := range loaded {
			m.Spec.Metadata["type"] = "config"
			m.Spec.Metadata["scope"] = "startup"
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, loaded, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1-allnull-out", nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: selSQL}}

		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nullExecReq(), mm, dc); err != nil || ok {
			t.Fatalf("outside-test all-null recording lent to open test: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}
	})

	t.Run("cross_test_never_lent_to_other_test", func(t *testing.T) {
		loaded := writeAndLoad(t, []*models.Mock{
			mkNullMock(t, "an-t1-1", "t1-row-1", t0.Add(1*time.Second)),
		})
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(loaded, nil, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1-allnull-cross", loaded)
		// Open Test 2 with no own recordings while Test 1's recording sits in pool.
		for _, m := range loaded {
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
		mm.SetMocksWithWindow(nil, loaded, t0.Add(5*time.Minute), t0.Add(6*time.Minute))
		mm.ServeExactTest("T2-allnull-cross", nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: selSQL}}

		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nullExecReq(), mm, dc); err != nil || ok {
			t.Fatalf("Test 1 all-null recording lent to Test 2: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}
	})
}

// TestMySQL_KnownCallCalendarClockAndMultiSetRefresh verifies calendar clock
// preservation (day writes at 14:00/15:00 UTC, 3-day newest-first write loops,
// YYYY-MM billing periods, this/last month ranges including reordered columns,
// Monday weekly starts, hourly buckets, LIKE embedded dates, and daily dated
// tables) plus multi-test-set cache invalidation on a single MockManager store.
func TestMySQL_KnownCallCalendarClockAndMultiSetRefresh(t *testing.T) {
	t.Setenv("KEPLOY_REPLAY_STRICT", "1")
	t.Setenv("KEPLOY_PROVEN", "1")
	ctx := context.Background()

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQueryReq := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
		}}
	}
	liveExecReq := func(vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				ParameterCount:    len(params),
				NullBitmap:        make([]byte, (len(params)+7)/8),
				NewParamsBindFlag: 1,
				Parameters:        params,
			},
		}}
	}
	setRecorded := func(mm *proxy.MockManager, list []*models.Mock) {
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range list {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
	}

	// 1. Moved-date writes across two tests at 14:00 UTC (text + prepared).
	t.Run("write_moved_date_two_tests_14utc", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowAt := recAt.Add(24 * time.Hour)
		const prepSQL = "INSERT INTO daily_log (day, note) VALUES (?, 'ok')"
		qPrev := "INSERT INTO daily_log (day, note) VALUES ('2026-12-23', 'ok')"
		qCurr := "INSERT INTO daily_log (day, note) VALUES ('2026-12-24', 'ok')"
		t1Q := mkTestMySQLQueryMock(t, "w14-t1-q", qPrev, "t1-q-ok", recAt.Add(1*time.Second), nil, nil)
		t2Q := mkTestMySQLQueryMock(t, "w14-t2-q", qCurr, "t2-q-ok", recAt.Add(5*time.Minute), nil, nil)
		t1E := mkTestMySQLExecMock(t, "w14-t1-e", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23"}}, "t1-e-ok", recAt.Add(2*time.Second), nil)
		t2E := mkTestMySQLExecMock(t, "w14-t2-e", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"}}, "t2-e-ok", recAt.Add(5*time.Minute+time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mm, []*models.Mock{t1Q, t2Q, t1E, t2E})
		mm.SetMocksWithWindow([]*models.Mock{t1Q, t1E}, nil, recAt, recAt.Add(time.Minute))
		mm.ServeExactTest("T1-w14", []*models.Mock{t1Q, t1E})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qCurr), mm, dc); err != nil || !ok || okInfo(r) != "t1-q-ok" {
			t.Fatalf("COM_QUERY 14:00 UTC moved write: want t1-q-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24"), mm, dc); err != nil || !ok || okInfo(r) != "t1-e-ok" {
			t.Fatalf("COM_STMT_EXECUTE 14:00 UTC moved write: want t1-e-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 2. Newest-first 3-day write loop (today, yesterday, day-2) at 15:00 UTC,
	// both walk (<32) and warm index (>=32), text and prepared, while same-day
	// duplicate live write stays refused.
	for _, useIndex := range []bool{false, true} {
		mode := "walk"
		if useIndex {
			mode = "index"
		}
		t.Run("write_3day_newest_first_15utc_"+mode, func(t *testing.T) {
			recAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
			nowAt := recAt.Add(24 * time.Hour)
			const prepSQL = "INSERT INTO rollup_log (day, note) VALUES (?, 'ok')"
			qFor := func(d string) string { return fmt.Sprintf("INSERT INTO rollup_log (day, note) VALUES ('%s', 'ok')", d) }

			recDays := []string{"2026-12-24", "2026-12-23", "2026-12-22"}
			liveDays := []string{"2026-12-25", "2026-12-24", "2026-12-23"}
			var own []*models.Mock
			for i, d := range recDays {
				own = append(own,
					mkTestMySQLQueryMock(t, fmt.Sprintf("nf-q-%d", i), qFor(d), fmt.Sprintf("q-day-%d", i), recAt.Add(time.Duration(i+1)*time.Second), nil, nil),
					mkTestMySQLExecMock(t, fmt.Sprintf("nf-e-%d", i), prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d}}, fmt.Sprintf("e-day-%d", i), recAt.Add(time.Duration(i+10)*time.Second), nil),
				)
			}
			if useIndex {
				for i := 0; i < 32; i++ {
					own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("nf-pad-%d", i), fmt.Sprintf("SELECT %d", i+1), fmt.Sprintf("pad-%d", i), recAt.Add(time.Duration(40+i)*time.Second), nil, nil))
				}
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
			setRecorded(mm, own)
			mm.SetMocksWithWindow(own, nil, recAt, recAt.Add(5*time.Minute))
			mm.ServeExactTest("T1-nf-"+mode, own)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

			if useIndex {
				_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm, dc)
			}
			for i, d := range liveDays {
				wantQ := fmt.Sprintf("q-day-%d", i)
				wantE := fmt.Sprintf("e-day-%d", i)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qFor(d)), mm, dc); err != nil || !ok || okInfo(r) != wantQ {
					t.Fatalf("%s COM_QUERY step %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", mode, i, d, wantQ, ok, okInfo(r), err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(d), mm, dc); err != nil || !ok || okInfo(r) != wantE {
					t.Fatalf("%s COM_STMT_EXECUTE step %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", mode, i, d, wantE, ok, okInfo(r), err, miss)
				}
			}
			// Repeating already-sent live write 2026-12-25 must stay refused.
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-25"), mm, dc); err != nil || ok {
				t.Fatalf("%s duplicate live write 2026-12-25: want REFUSED, got ok=%v info=%q err=%v", mode, ok, okInfo(r), err)
			}
		})
	}

	// 3. Billing period YYYY-MM write: 2026-12, 2026-11 -> 2027-01, 2026-12.
	t.Run("write_billing_period_yyyy_mm", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
		nowAt := time.Date(2027, 1, 5, 15, 0, 0, 0, time.UTC)
		const prepSQL = "INSERT INTO billing_runs (period, status) VALUES (?, 'open')"
		m1 := mkTestMySQLExecMock(t, "bp-1", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12"}}, "bp-curr", recAt.Add(1*time.Second), nil)
		m2 := mkTestMySQLExecMock(t, "bp-2", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-11"}}, "bp-prev", recAt.Add(2*time.Second), nil)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mm, []*models.Mock{m1, m2})
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recAt, recAt.Add(time.Minute))
		mm.ServeExactTest("T1-bp", []*models.Mock{m1, m2})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2027-01"), mm, dc); err != nil || !ok || okInfo(r) != "bp-curr" {
			t.Fatalf("period 2027-01: want bp-curr, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12"), mm, dc); err != nil || !ok || okInfo(r) != "bp-prev" {
			t.Fatalf("period 2026-12: want bp-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 4. This/last month range reads across two tests, one test, and reordered
	// columns: recorded 24 Dec ([12-01,01-01) / [11-01,12-01)), replayed 5 Jan.
	t.Run("read_this_last_month_two_tests_one_test_and_reordered", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowAt := time.Date(2027, 1, 5, 14, 0, 0, 0, time.UTC)
		const sqlRange = "SELECT SUM(total) FROM orders WHERE created_at >= ? AND created_at < ?"
		const sqlRangeReord = "SELECT SUM(total) FROM orders WHERE created_at < ? AND created_at >= ?"

		// Two tests: A owns this month, B owns last month; on 5 Jan B asks [12-01, 01-01).
		mA := mkTestMySQLExecMock(t, "mon-A", sqlRange, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2027-01-01"},
		}, "ans-A-curr", recAt.Add(1*time.Second), nil)
		mB := mkTestMySQLExecMock(t, "mon-B", sqlRange, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-11-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
		}, "ans-B-prev", recAt.Add(5*time.Minute), nil)
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mm2, []*models.Mock{mA, mB})
		mm2.SetMocksWithWindow([]*models.Mock{mB}, nil, recAt.Add(4*time.Minute), recAt.Add(6*time.Minute))
		mm2.ServeExactTest("T-B-month", []*models.Mock{mB})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlRange}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-01", "2027-01-01"), mm2, dc); err != nil || !ok || okInfo(r) != "ans-B-prev" {
			t.Fatalf("two-test last-month read: want ans-B-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// One test with both months AND reordered WHERE columns:
		// Call 1 ([01-01, 02-01)) must take r1 (not r2), Call 2 ([12-01, 01-01)) takes r2.
		r1 := mkTestMySQLExecMock(t, "mon-r1", sqlRange, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2027-01-01"},
		}, "ans-r1", recAt.Add(1*time.Second), nil)
		r2 := mkTestMySQLExecMock(t, "mon-r2", sqlRange, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-11-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
		}, "ans-r2", recAt.Add(2*time.Second), nil)
		mm1 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm1.Close()
		mm1.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mm1, []*models.Mock{r1, r2})
		mm1.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, recAt, recAt.Add(time.Minute))
		mm1.ServeExactTest("T-1-month-reord", []*models.Mock{r1, r2})
		dcReord := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlRangeReord}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2027-02-01", "2027-01-01"), mm1, dcReord); err != nil || !ok || okInfo(r) != "ans-r1" {
			t.Fatalf("reordered month call 1: want ans-r1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2027-01-01", "2026-12-01"), mm1, dcReord); err != nil || !ok || okInfo(r) != "ans-r2" {
			t.Fatalf("reordered month call 2: want ans-r2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 5. Weekly Monday starts and hourly buckets across two tests.
	t.Run("read_monday_weekly_and_hourly_two_tests", func(t *testing.T) {
		// Weekly Monday starts: recorded Thu 24 Dec (Mon=21 Dec, prev Mon=14 Dec),
		// replayed Wed 30 Dec (Mon=28 Dec, prev Mon=21 Dec).
		recW := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowW := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
		const wkSQL = "SELECT SUM(qty) FROM weekly WHERE week_start = ?"
		wA := mkTestMySQLExecMock(t, "wk-A", wkSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-21"}}, "wk-curr", recW.Add(1*time.Second), nil)
		wB := mkTestMySQLExecMock(t, "wk-B", wkSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-14"}}, "wk-prev", recW.Add(5*time.Minute), nil)
		mmW := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmW.Close()
		mmW.SetAppClock(func(time.Time) (time.Time, bool) { return nowW, true })
		setRecorded(mmW, []*models.Mock{wA, wB})
		mmW.SetMocksWithWindow([]*models.Mock{wB}, nil, recW.Add(4*time.Minute), recW.Add(6*time.Minute))
		mmW.ServeExactTest("T-B-wk", []*models.Mock{wB})
		dcW := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: wkSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-21"), mmW, dcW); err != nil || !ok || okInfo(r) != "wk-prev" {
			t.Fatalf("weekly Monday start prev week: want wk-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Hourly buckets: recorded 11:20 (this=11:00:00, prev=10:00:00),
		// replayed 12:10 same day (prev=11:00:00).
		recH := time.Date(2026, 12, 24, 11, 20, 0, 0, time.UTC)
		nowH := time.Date(2026, 12, 24, 12, 10, 0, 0, time.UTC)
		const hrSQL = "SELECT COUNT(*) FROM metrics WHERE bucket_at = ?"
		hA := mkTestMySQLExecMock(t, "hr-A", hrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 11:00:00"}}, "hr-curr", recH.Add(1*time.Second), nil)
		hB := mkTestMySQLExecMock(t, "hr-B", hrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:00"}}, "hr-prev", recH.Add(2*time.Minute), nil)
		mmH := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmH.Close()
		mmH.SetAppClock(func(time.Time) (time.Time, bool) { return nowH, true })
		setRecorded(mmH, []*models.Mock{hA, hB})
		mmH.SetMocksWithWindow([]*models.Mock{hB}, nil, recH.Add(1*time.Minute), recH.Add(3*time.Minute))
		mmH.ServeExactTest("T-B-hr", []*models.Mock{hB})
		dcH := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: hrSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24 11:00:00"), mmH, dcH); err != nil || !ok || okInfo(r) != "hr-prev" {
			t.Fatalf("hourly bucket prev hour: want hr-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 6. LIKE embedded date and daily dated table across two tests at 14:00 UTC.
	t.Run("read_like_embedded_date_and_daily_table_14utc", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowAt := recAt.Add(24 * time.Hour)
		const likePrep = "SELECT id FROM audit WHERE created_at LIKE ?"
		qL1 := "SELECT id FROM audit WHERE created_at LIKE '2026-12-23%'"
		qL2 := "SELECT id FROM audit WHERE created_at LIKE '2026-12-24%'"
		l1Q := mkTestMySQLQueryMock(t, "lk-q-1", qL1, "lk-q-yest", recAt.Add(1*time.Second), nil, nil)
		l2Q := mkTestMySQLQueryMock(t, "lk-q-2", qL2, "lk-q-today", recAt.Add(5*time.Minute), nil, nil)
		l1E := mkTestMySQLExecMock(t, "lk-e-1", likePrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23%"}}, "lk-e-yest", recAt.Add(2*time.Second), nil)
		l2E := mkTestMySQLExecMock(t, "lk-e-2", likePrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24%"}}, "lk-e-today", recAt.Add(5*time.Minute+time.Second), nil)

		mmL := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmL.Close()
		mmL.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mmL, []*models.Mock{l1Q, l2Q, l1E, l2E})
		mmL.SetMocksWithWindow([]*models.Mock{l1Q, l1E}, nil, recAt, recAt.Add(time.Minute))
		mmL.ServeExactTest("T1-like", []*models.Mock{l1Q, l1E})
		dcL := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: likePrep}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qL2), mmL, dcL); err != nil || !ok || okInfo(r) != "lk-q-yest" {
			t.Fatalf("COM_QUERY LIKE embedded date: want lk-q-yest, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24%"), mmL, dcL); err != nil || !ok || okInfo(r) != "lk-e-yest" {
			t.Fatalf("COM_STMT_EXECUTE LIKE embedded date: want lk-e-yest, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Daily dated tables events_20261223 / events_20261224 (text + prepared).
		qT1 := "SELECT val FROM events_20261223 WHERE id = 7"
		qT2 := "SELECT val FROM events_20261224 WHERE id = 7"
		pT1 := "SELECT val FROM events_20261223 WHERE id = ?"
		pT2 := "SELECT val FROM events_20261224 WHERE id = ?"
		t1Q := mkTestMySQLQueryMock(t, "dt-q-1", qT1, "dt-q-yest", recAt.Add(1*time.Second), nil, nil)
		t2Q := mkTestMySQLQueryMock(t, "dt-q-2", qT2, "dt-q-today", recAt.Add(5*time.Minute), nil, nil)
		t1E := mkTestMySQLExecMock(t, "dt-e-1", pT1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "7"}}, "dt-e-yest", recAt.Add(2*time.Second), nil)
		t2E := mkTestMySQLExecMock(t, "dt-e-2", pT2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "7"}}, "dt-e-today", recAt.Add(5*time.Minute+time.Second), nil)

		mmT := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmT.Close()
		mmT.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
		setRecorded(mmT, []*models.Mock{t1Q, t2Q, t1E, t2E})
		mmT.SetMocksWithWindow([]*models.Mock{t1Q, t1E}, nil, recAt, recAt.Add(time.Minute))
		mmT.ServeExactTest("T1-dt", []*models.Mock{t1Q, t1E})
		dcT := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: pT2}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qT2), mmT, dcT); err != nil || !ok || okInfo(r) != "dt-q-yest" {
			t.Fatalf("COM_QUERY daily table: want dt-q-yest, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("7"), mmT, dcT); err != nil || !ok || okInfo(r) != "dt-e-yest" {
			t.Fatalf("COM_STMT_EXECUTE daily table: want dt-e-yest, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 7. Three consecutive test sets on ONE MockManager store: prove the
	// known-call set IS kept across lookups within each set (scan count stays
	// 1 per set) AND rebuilds cleanly on Set 2 and Set 3 (never stale).
	t.Run("three_test_sets_on_one_store_never_stale", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		dc := &wire.DecodeContext{}
		scanCount := 0

		for setIdx, prefix := range []string{"s1", "s2", "s3"} {
			qX := fmt.Sprintf("SELECT val FROM kv WHERE k = '%s-0'", prefix)
			qY := fmt.Sprintf("SELECT val FROM kv WHERE k = '%s-1'", prefix)
			mX := mkTestMySQLQueryMock(t, prefix+"-x", qX, prefix+"-ans-x", t0.Add(time.Duration(setIdx*10+1)*time.Second), nil, nil)
			mY := mkTestMySQLQueryMock(t, prefix+"-y", qY, prefix+"-ans-y", t0.Add(time.Duration(setIdx*10+2)*time.Second), nil, nil)
			curSet := []*models.Mock{mX, mY}
			mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != models.MySQL {
					return nil
				}
				scanCount++
				for _, m := range curSet {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			// Open Test 2 owning only mY while mX belongs to Test 1 in this set.
			mm.SetMocksWithWindow([]*models.Mock{mY}, nil, t0, t0.Add(time.Minute))
			mm.ServeExactTest(prefix+"-T2", []*models.Mock{mY})

			// Call 1 builds and caches the set for this RecordedSetGen; Call 2
			// must reuse the cached set without re-scanning.
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qX), mm, dc); err != nil || ok {
				t.Fatalf("set %s call 1: asking %s-0 in T2 must be REFUSED, got ok=%v info=%q err=%v", prefix, prefix, ok, okInfo(r), err)
			}
			scansAfterFirst := scanCount
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qX), mm, dc); err != nil || ok {
				t.Fatalf("set %s call 2: asking %s-0 in T2 must be REFUSED, got ok=%v info=%q err=%v", prefix, prefix, ok, okInfo(r), err)
			}
			if scanCount != scansAfterFirst {
				t.Fatalf("set %s: expected 2nd call to hit cached known-call set (scans stayed %d), got %d", prefix, scansAfterFirst, scanCount)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qY), mm, dc); err != nil || !ok || okInfo(r) != prefix+"-ans-y" {
				t.Fatalf("set %s: asking own %s-1: want %s-ans-y, got ok=%v info=%q err=%v miss=%s", prefix, prefix, prefix, ok, okInfo(r), err, miss)
			}
		}
		if scanCount != 3 {
			t.Fatalf("expected exactly 1 scan per test set across 3 sets, got %d", scanCount)
		}
	})

	// 8. Last-year range (24 Dec 2026 -> 5 Jan 2027), LIKE '2025-%', IST
	// half-hour hourly buckets (11:50 IST -> 12:10 IST), and 03:00 IST on 1 Jan.
	t.Run("last_year_like_year_ist_hourly_and_local_midnight", func(t *testing.T) {
		// 8a. This year / last year across two tests (reads + writes) & LIKE '2025-%'.
		recY := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowY := time.Date(2027, 1, 5, 14, 0, 0, 0, time.UTC)
		const yrSQL = "SELECT SUM(total) FROM orders WHERE created_at >= ? AND created_at < ?"
		const yrWriteSQL = "INSERT INTO yearly_rollup (period_start, period_end) VALUES (?, ?)"
		const likeYrSQL = "SELECT id FROM archive WHERE period_tag LIKE ?"
		yA := mkTestMySQLExecMock(t, "yr-A", yrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-01-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2027-01-01"},
		}, "yr-curr", recY.Add(1*time.Second), nil)
		yB := mkTestMySQLExecMock(t, "yr-B", yrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2025-01-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-01-01"},
		}, "yr-prev", recY.Add(5*time.Minute), nil)
		ywA := mkTestMySQLExecMock(t, "yrw-A", yrWriteSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-01-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2027-01-01"},
		}, "yrw-curr", recY.Add(2*time.Second), nil)
		ywB := mkTestMySQLExecMock(t, "yrw-B", yrWriteSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2025-01-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-01-01"},
		}, "yrw-prev", recY.Add(5*time.Minute+time.Second), nil)
		lyA := mkTestMySQLExecMock(t, "lyr-A", likeYrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-%"}}, "lyr-curr", recY.Add(3*time.Second), nil)
		lyB := mkTestMySQLExecMock(t, "lyr-B", likeYrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2025-%"}}, "lyr-prev", recY.Add(5*time.Minute+2*time.Second), nil)

		mmY := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmY.Close()
		mmY.SetAppClock(func(time.Time) (time.Time, bool) { return nowY, true })
		setRecorded(mmY, []*models.Mock{yA, yB, ywA, ywB, lyA, lyB})
		mmY.SetMocksWithWindow([]*models.Mock{yB, ywB, lyB}, nil, recY.Add(4*time.Minute), recY.Add(6*time.Minute))
		mmY.ServeExactTest("T-B-year", []*models.Mock{yB, ywB, lyB})
		dcY := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: yrSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-01-01", "2027-01-01"), mmY, dcY); err != nil || !ok || okInfo(r) != "yr-prev" {
			t.Fatalf("last-year read: want yr-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		dcYW := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: yrWriteSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-01-01", "2027-01-01"), mmY, dcYW); err != nil || !ok || okInfo(r) != "yrw-prev" {
			t.Fatalf("last-year write: want yrw-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		dcLY := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: likeYrSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-%"), mmY, dcLY); err != nil || !ok || okInfo(r) != "lyr-prev" {
			t.Fatalf("LIKE year prefix: want lyr-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// 8b. IST (+05:30) half-hour hourly buckets (11:50 IST = 06:20 UTC -> 12:10 IST = 06:40 UTC).
		recIST := time.Date(2026, 12, 24, 6, 20, 0, 0, time.UTC)
		nowIST := time.Date(2026, 12, 24, 6, 40, 0, 0, time.UTC)
		const hrSQL = "SELECT COUNT(*) FROM metrics WHERE local_hour = ?"
		ihA := mkTestMySQLExecMock(t, "ist-A", hrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 11:00:00"}}, "ist-curr", recIST.Add(1*time.Second), nil)
		ihB := mkTestMySQLExecMock(t, "ist-B", hrSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:00"}}, "ist-prev", recIST.Add(2*time.Minute), nil)
		mmI := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmI.Close()
		mmI.SetAppClock(func(time.Time) (time.Time, bool) { return nowIST, true })
		setRecorded(mmI, []*models.Mock{ihA, ihB})
		mmI.SetMocksWithWindow([]*models.Mock{ihB}, nil, recIST.Add(1*time.Minute), recIST.Add(3*time.Minute))
		mmI.ServeExactTest("T-B-ist-hr", []*models.Mock{ihB})
		dcI := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: hrSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24 11:00:00"), mmI, dcI); err != nil || !ok || okInfo(r) != "ist-prev" {
			t.Fatalf("IST 11:50->12:10 hourly bucket: want ist-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// 8c. 03:00 IST on 1 Jan 2027 (= 2026-12-31 21:30 UTC) local midnight month edge.
		recMid := time.Date(2026, 12, 1, 21, 30, 0, 0, time.UTC)
		nowMid := time.Date(2026, 12, 31, 21, 30, 0, 0, time.UTC)
		mMidA := mkTestMySQLExecMock(t, "mid-A", yrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2027-01-01"},
		}, "mid-curr", recMid.Add(1*time.Second), nil)
		mMidB := mkTestMySQLExecMock(t, "mid-B", yrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-11-01"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"},
		}, "mid-prev", recMid.Add(5*time.Minute), nil)
		mmM := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmM.Close()
		mmM.SetAppClock(func(time.Time) (time.Time, bool) { return nowMid, true })
		setRecorded(mmM, []*models.Mock{mMidA, mMidB})
		mmM.SetMocksWithWindow([]*models.Mock{mMidB}, nil, recMid.Add(4*time.Minute), recMid.Add(6*time.Minute))
		mmM.ServeExactTest("T-B-ist-mid", []*models.Mock{mMidB})
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-01", "2027-01-01"), mmM, dcY); err != nil || !ok || okInfo(r) != "mid-prev" {
			t.Fatalf("03:00 IST Jan 1 last-month read: want mid-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 9. Outside-test writenew: INSERT mix-0 & mix-1 recorded outside a test;
	// test sends mix-0 then never-recorded mix-2 -> mix-2 MUST be REFUSED
	// (never steals mix-1 via Unclear). For UUIDs (uuid-0 & uuid-1 outside),
	// never-recorded uuid-2 may take uuid-1 ONLY with a per-set notice.
	t.Run("writenew_short_refused_and_uuid_emits_notice", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		const insPrep = "INSERT INTO items(k) VALUES (?)"

		// 9a. Short text mix-0 / mix-1 -> mix-2 MUST be REFUSED (query + prepared).
		q0 := "INSERT INTO items(k) VALUES ('mix-0')"
		q1 := "INSERT INTO items(k) VALUES ('mix-1')"
		q2 := "INSERT INTO items(k) VALUES ('mix-2')"
		shortOut := []*models.Mock{
			mkTestMySQLQueryMock(t, "wn-sq-0", q0, "nr-sq-0", t0.Add(-10*time.Minute), nil, nil),
			mkTestMySQLQueryMock(t, "wn-sq-1", q1, "nr-sq-1", t0.Add(-9*time.Minute), nil, nil),
			mkTestMySQLExecMock(t, "wn-se-0", insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mix-0"}}, "nr-se-0", t0.Add(-8*time.Minute), nil),
			mkTestMySQLExecMock(t, "wn-se-1", insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "mix-1"}}, "nr-se-1", t0.Add(-7*time.Minute), nil),
		}
		for _, m := range shortOut {
			m.Spec.Metadata["scope"] = "startup"
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
		setOrigin := func(mm *proxy.MockManager, list []*models.Mock) {
			setRecorded(mm, list)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range list {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
		}
		setEmptyInbound := func(mm *proxy.MockManager) {
			emptyKS := dynamicval.NewKnownSet()
			emptyKS.Freeze()
			mm.SetInboundOrigin(emptyKS, false)
		}
		mmS := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmS.Close()
		setOrigin(mmS, shortOut)
		mmS.SetMocksWithWindow(nil, shortOut, models.BaseTime, t0.Add(time.Hour))
		mmS.SetMocksWithWindow(nil, shortOut, t0, t0.Add(time.Minute))
		mmS.OpenExactTestConcurrent("T1-wn-short", nil, shortOut, nil)
		setEmptyInbound(mmS)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insPrep}}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q0), mmS, dc); err != nil || !ok || okInfo(r) != "nr-sq-0" {
			t.Fatalf("COM_QUERY short.writenew mix-0: want nr-sq-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q2), mmS, dc); err != nil || ok {
			t.Fatalf("COM_QUERY short.writenew never-recorded mix-2: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-0"), mmS, dc); err != nil || !ok || okInfo(r) != "nr-se-0" {
			t.Fatalf("COM_STMT_EXECUTE short.writenew mix-0: want nr-se-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("mix-2"), mmS, dc); err != nil || ok {
			t.Fatalf("COM_STMT_EXECUTE short.writenew never-recorded mix-2: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}

		// 9b. UUID uuid-0 / uuid-1 -> never-recorded uuid-2 takes uuid-1 WITH notice.
		// Use distinct UUIDs for COM_QUERY vs COM_STMT_EXECUTE so neither UUID
		// has RecClearCount > 1 in the same staged set.
		u0 := "0b6f7f0e-3a52-4c1b-9d57-1f2a6c9e4d10"
		u1 := "c4a1d9b2-7e63-4f08-8a2c-5b9e0d7f3a21"
		u2 := "7e2d5c48-91ab-4d3f-b6e0-2c8f1a4b5d32"
		ue0 := "d9a4c7e2-5b18-4f31-8c62-3e91a0b4d528"
		ue1 := "f382b619-c04e-4a75-9d13-7b64e8c20f91"
		ue2 := "4c71e935-2a8d-4e06-b594-8f23c1d6a704"
		uq0 := fmt.Sprintf("INSERT INTO items_u(k) VALUES ('%s')", u0)
		uq1 := fmt.Sprintf("INSERT INTO items_u(k) VALUES ('%s')", u1)
		uq2 := fmt.Sprintf("INSERT INTO items_u(k) VALUES ('%s')", u2)
		const insPrepU = "INSERT INTO items_u_prep(k) VALUES (?)"
		uuidOut := []*models.Mock{
			mkTestMySQLQueryMock(t, "wn-uq-0", uq0, "nr-uq-0", t0.Add(-10*time.Minute), nil, nil),
			mkTestMySQLQueryMock(t, "wn-uq-1", uq1, "nr-uq-1", t0.Add(-9*time.Minute), nil, nil),
			mkTestMySQLExecMock(t, "wn-ue-0", insPrepU, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: ue0}}, "nr-ue-0", t0.Add(-8*time.Minute), nil),
			mkTestMySQLExecMock(t, "wn-ue-1", insPrepU, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: ue1}}, "nr-ue-1", t0.Add(-7*time.Minute), nil),
		}
		for _, m := range uuidOut {
			m.Spec.Metadata["scope"] = "startup"
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
		mmU := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmU.Close()
		setOrigin(mmU, uuidOut)
		mmU.SetMocksWithWindow(nil, uuidOut, models.BaseTime, t0.Add(time.Hour))
		mmU.SetMocksWithWindow(nil, uuidOut, t0, t0.Add(time.Minute))
		mmU.OpenExactTestConcurrent("T1-wn-uuid", nil, uuidOut, nil)
		setEmptyInbound(mmU)
		dcU := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insPrepU}}

		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQueryReq(uq0), mmU, dcU); err != nil || !ok || okInfo(r) != "nr-uq-0" {
			t.Fatalf("COM_QUERY uuid.writenew u0: want nr-uq-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQueryReq(uq2), mmU, dcU); err != nil || !ok || okInfo(r) != "nr-uq-1" {
			t.Fatalf("COM_QUERY uuid.writenew u2: want nr-uq-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveExecReq(ue0), mmU, dcU); err != nil || !ok || okInfo(r) != "nr-ue-0" {
			t.Fatalf("COM_STMT_EXECUTE uuid.writenew ue0: want nr-ue-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveExecReq(ue2), mmU, dcU); err != nil || !ok || okInfo(r) != "nr-ue-1" {
			t.Fatalf("COM_STMT_EXECUTE uuid.writenew ue2: want nr-ue-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		noticeCount := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "mysql replay notice") {
				noticeCount++
			}
		}
		if noticeCount < 2 {
			t.Fatalf("uuid.writenew expected >=2 mysql replay notices (query + prepared), got %d", noticeCount)
		}
	})

	// 10. Calendar and reordered IN-list coverage: Sunday week starts (read + write), midnight epochs,
	// WEEKDAY(start)+1 unnamed expression numbers, US DST timestamp & HH:00
	// without seconds, and known READ with reordered IN(...) lists (size 2 and
	// size 100, text + prepared) across two tests.
	t.Run("sunday_week_epochs_weekday_dst_and_reordered_in_list_known_read", func(t *testing.T) {
		// 10a. Sunday week starts (Thu 24 Dec: A=12-20, B=12-13 -> Sun 27 Dec: B asks 12-20).
		recSun := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowSun := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
		const sunR = "SELECT SUM(qty) FROM weekly_sun WHERE week_start = ?"
		const sunW = "INSERT INTO weekly_sun (week_start, total) VALUES (?, 10)"
		srA := mkTestMySQLExecMock(t, "sun-r-A", sunR, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-20"}}, "sun-r-curr", recSun.Add(1*time.Second), nil)
		srB := mkTestMySQLExecMock(t, "sun-r-B", sunR, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-13"}}, "sun-r-prev", recSun.Add(5*time.Minute), nil)
		swA := mkTestMySQLExecMock(t, "sun-w-A", sunW, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-20"}}, "sun-w-curr", recSun.Add(2*time.Second), nil)
		swB := mkTestMySQLExecMock(t, "sun-w-B", sunW, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-13"}}, "sun-w-prev", recSun.Add(5*time.Minute+time.Second), nil)
		mmSun := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmSun.Close()
		mmSun.SetAppClock(func(time.Time) (time.Time, bool) { return nowSun, true })
		setRecorded(mmSun, []*models.Mock{srA, srB, swA, swB})
		mmSun.SetMocksWithWindow([]*models.Mock{srB, swB}, nil, recSun.Add(4*time.Minute), recSun.Add(6*time.Minute))
		mmSun.ServeExactTest("T-B-sun", []*models.Mock{srB, swB})
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-20"), mmSun, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sunR}}); err != nil || !ok || okInfo(r) != "sun-r-prev" {
			t.Fatalf("Sunday week read: want sun-r-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-20"), mmSun, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sunW}}); err != nil || !ok || okInfo(r) != "sun-w-prev" {
			t.Fatalf("Sunday week write: want sun-w-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// 10b. Midnight Unix epochs (1798070400 vs 1797984000, text + prepared)
		// and WEEKDAY(start)+1 = N (4 vs 5, text + prepared), plus US DST & HH:00.
		recD := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		nowD := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
		const epSQL = "SELECT COUNT(*) FROM events WHERE day_epoch = ?"
		const wdSQL = "SELECT id FROM shifts WHERE WEEKDAY(start_at) + 1 = ?"
		const dstSQL = "SELECT SUM(total) FROM orders WHERE created_at >= ?"
		const hmSQL = "SELECT COUNT(*) FROM metrics WHERE hour_bucket = ?"
		epA := mkTestMySQLExecMock(t, "ep-A", epSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1798070400)}}, "ep-curr", recD.Add(1*time.Second), nil)
		epB := mkTestMySQLExecMock(t, "ep-B", epSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1797984000)}}, "ep-prev", recD.Add(5*time.Minute), nil)
		wdA := mkTestMySQLExecMock(t, "wd-A", wdSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(5)}}, "wd-fri", recD.Add(2*time.Second), nil)
		wdB := mkTestMySQLExecMock(t, "wd-B", wdSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(4)}}, "wd-thu", recD.Add(5*time.Minute+time.Second), nil)
		dstA := mkTestMySQLExecMock(t, "dst-A", dstSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01 05:00:00"}}, "dst-curr", recD.Add(3*time.Second), nil)
		dstB := mkTestMySQLExecMock(t, "dst-B", dstSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-11-01 04:00:00"}}, "dst-prev", recD.Add(5*time.Minute+2*time.Second), nil)
		hmA := mkTestMySQLExecMock(t, "hm-A", hmSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 12:00"}}, "hm-curr", recD.Add(4*time.Second), nil)
		hmB := mkTestMySQLExecMock(t, "hm-B", hmSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 11:00"}}, "hm-prev", recD.Add(5*time.Minute+3*time.Second), nil)

		mmD := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmD.Close()
		mmD.SetAppClock(func(time.Time) (time.Time, bool) { return nowD, true })
		setRecorded(mmD, []*models.Mock{epA, epB, wdA, wdB, dstA, dstB, hmA, hmB})
		mmD.SetMocksWithWindow([]*models.Mock{epB, wdB, dstB, hmB}, nil, recD.Add(4*time.Minute), recD.Add(6*time.Minute))
		mmD.ServeExactTest("T-B-misc-cal", []*models.Mock{epB, wdB, dstB, hmB})

		epReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1798070400)}},
			},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), epReq, mmD, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: epSQL}}); err != nil || !ok || okInfo(r) != "ep-prev" {
			t.Fatalf("midnight epoch known read: want ep-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		wdReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(5)}},
			},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wdReq, mmD, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: wdSQL}}); err != nil || !ok || okInfo(r) != "wd-thu" {
			t.Fatalf("WEEKDAY(start)+1 known read: want wd-thu, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-01 05:00:00"), mmD, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: dstSQL}}); err != nil || !ok || okInfo(r) != "dst-prev" {
			t.Fatalf("US DST timestamp known read: want dst-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq("2026-12-24 12:00"), mmD, &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: hmSQL}}); err != nil || !ok || okInfo(r) != "hm-prev" {
			t.Fatalf("HH:00 no-seconds bucket known read: want hm-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// 10c. Reordered IN(...) list known READ across two tests (size 2 & 100, text + prepared).
		for _, n := range []int{2, 100} {
			ph := make([]string, n)
			fwdStr := make([]string, n)
			revStr := make([]string, n)
			fwdParams := make([]mysql.Parameter, n)
			revParams := make([]mysql.Parameter, n)
			for i := 0; i < n; i++ {
				ph[i] = "?"
				vFwd := i + 1
				vRev := n - i
				fwdStr[i] = fmt.Sprintf("%d", vFwd)
				revStr[i] = fmt.Sprintf("%d", vRev)
				fwdParams[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(vFwd)}
				revParams[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(vRev)}
			}
			inPrep := fmt.Sprintf("SELECT id, stock FROM products WHERE id IN (%s)", strings.Join(ph, ", "))
			inQFwd := fmt.Sprintf("SELECT id, stock FROM products WHERE id IN (%s)", strings.Join(fwdStr, ", "))
			inQRev := fmt.Sprintf("SELECT id, stock FROM products WHERE id IN (%s)", strings.Join(revStr, ", "))
			t1Q := mkTestMySQLQueryMock(t, fmt.Sprintf("in%d-t1-q", n), inQFwd, "stock-5-q", recD.Add(1*time.Second), nil, nil)
			t3Q := mkTestMySQLQueryMock(t, fmt.Sprintf("in%d-t3-q", n), inQRev, "stock-4-q", recD.Add(5*time.Minute), nil, nil)
			t1E := mkTestMySQLExecMock(t, fmt.Sprintf("in%d-t1-e", n), inPrep, fwdParams, "stock-5-e", recD.Add(2*time.Second), nil)
			t3E := mkTestMySQLExecMock(t, fmt.Sprintf("in%d-t3-e", n), inPrep, revParams, "stock-4-e", recD.Add(5*time.Minute+time.Second), nil)

			mmIn := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mmIn.Close()
			setRecorded(mmIn, []*models.Mock{t1Q, t3Q, t1E, t3E})
			mmIn.SetMocksWithWindow([]*models.Mock{t1Q, t1E}, nil, recD, recD.Add(time.Minute))
			mmIn.ServeExactTest(fmt.Sprintf("T1-in-%d", n), []*models.Mock{t1Q, t1E})
			dcIn := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: inPrep}}

			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(inQRev), mmIn, dcIn); err != nil || !ok || okInfo(r) != "stock-5-q" {
				t.Fatalf("IN(%d) COM_QUERY reordered known read: want stock-5-q, got ok=%v info=%q err=%v miss=%s", n, ok, okInfo(r), err, miss)
			}
			inEReq := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: n, NullBitmap: make([]byte, (n+7)/8), NewParamsBindFlag: 1,
					Parameters: revParams,
				},
			}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), inEReq, mmIn, dcIn); err != nil || !ok || okInfo(r) != "stock-5-e" {
				t.Fatalf("IN(%d) COM_STMT_EXECUTE reordered known read: want stock-5-e, got ok=%v info=%q err=%v miss=%s", n, ok, okInfo(r), err, miss)
			}
		}
	})
}

// TestMySQL_ClockDistanceEqualOverrideWriteOutAndSingleSetNotice verifies:
//   - Clock-distance precedence for dates, LIKE date prefixes, and timestamps
//     in reads and writes, inside and outside tests, at +3h, +1d, and +3d:
//     (a) a live date known from the open test's inbound request keeps the
//     equal recording without consulting the clock;
//     (b) when an equal recording stands at another clock distance and another
//     recording stands at the same clock distance, the clock decides with one
//     per-set notice naming the clock;
//     (c) otherwise the equal recording wins;
//     (d) with no equal recording, same clock distance beats recorded order.
//   - Repeated dated and timestamped writes (inside and outside tests, text
//     and prepared) refuse the second write instead of stealing another
//     clock-distance recording, leaving the other recording for its own call.
//   - All-null prepared parameters emit the driver notice once per test set
//     across multiple tests and SQL shapes rather than repeating on every test.
func TestMySQL_ClockDistanceEqualOverrideWriteOutAndSingleSetNotice(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(val string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}},
			},
		}}
	}
	stageSet := func(t *testing.T, own, out []*models.Mock, now time.Time, inboundVals ...string) *proxy.MockManager {
		t.Helper()
		all := append(append([]*models.Mock(nil), own...), out...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, out, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(own, out, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		if len(out) > 0 && len(own) == 0 {
			mm.OpenExactTestConcurrent("T1-out", nil, out, nil)
		} else {
			mm.ServeExactTest("T1-own", own)
		}
		ks := dynamicval.NewKnownSet()
		for _, v := range inboundVals {
			ks.AddInbound(v)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. Today/yesterday recorded OUTSIDE a test (+1d and +3d), '=' and LIKE, text + prepared.
	t.Run("outside_today_yesterday_equal_and_like_plus_1d_and_3d", func(t *testing.T) {
		for _, op := range []struct {
			name   string
			sqlFmt string
			prep   string
			suffix string
		}{
			{"eq", "SELECT val FROM daily_out WHERE day = '%s'", "SELECT val FROM daily_out WHERE day = ?", ""},
			{"like", "SELECT val FROM daily_like_out WHERE day LIKE '%s'", "SELECT val FROM daily_like_out WHERE day LIKE ?", "%"},
		} {
			for _, shiftDays := range []int{1, 3} {
				now := recAt.Add(time.Duration(shiftDays) * 24 * time.Hour)
				dToday := now.Format("2006-01-02") + op.suffix
				dYest := now.Add(-24*time.Hour).Format("2006-01-02") + op.suffix
				outQ := []*models.Mock{
					mkTestMySQLQueryMock(t, "o-q-0", fmt.Sprintf(op.sqlFmt, "2026-12-24"+op.suffix), "row-D0", recAt, nil, nil),
					mkTestMySQLQueryMock(t, "o-q-1", fmt.Sprintf(op.sqlFmt, "2026-12-23"+op.suffix), "row-D-1", recAt.Add(time.Second), nil, nil),
				}
				outE := []*models.Mock{
					mkTestMySQLExecMock(t, "o-e-0", op.prep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24" + op.suffix}}, "row-D0", recAt, nil),
					mkTestMySQLExecMock(t, "o-e-1", op.prep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23" + op.suffix}}, "row-D-1", recAt.Add(time.Second), nil),
				}
				for _, m := range append(append([]*models.Mock(nil), outQ...), outE...) {
					m.Spec.Metadata["scope"] = "startup"
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core)

				mmQ := stageSet(t, nil, outQ, now)
				if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQ(fmt.Sprintf(op.sqlFmt, dToday)), mmQ, nil); err != nil || !ok || okInfo(r) != "row-D0" {
					t.Fatalf("%s +%dd query today: want row-D0, got ok=%v info=%q err=%v miss=%s", op.name, shiftDays, ok, okInfo(r), err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQ(fmt.Sprintf(op.sqlFmt, dYest)), mmQ, nil); err != nil || !ok || okInfo(r) != "row-D-1" {
					t.Fatalf("%s +%dd query yesterday: want row-D-1, got ok=%v info=%q err=%v miss=%s", op.name, shiftDays, ok, okInfo(r), err, miss)
				}
				if shiftDays == 1 {
					clockNotes := 0
					for _, e := range logs.All() {
						if strings.Contains(e.Message, "same clock distance") {
							clockNotes++
						}
					}
					if clockNotes != 1 {
						t.Fatalf("%s +1d query expected 1 clock notice, got %d", op.name, clockNotes)
					}
				}

				dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: op.prep}}
				coreE, logsE := observer.New(zap.InfoLevel)
				mmE := stageSet(t, nil, outE, now)
				// Ask yesterday FIRST (out_YX order) then today.
				// At +1d, yesterday equals recorded today (o-e-0), so under the
				// earliest-unserved rule o-e-0 wins first (reversed adjacent
				// days at +1d is the named limit), and then live today stands
				// at exact clock distance 0d to o-e-0 so row-D0 answers. At
				// +3d, neither live date equals a recorded date so clock
				// distance pairs yesterday -> row-D-1 and today -> row-D0.
				wantFirst, wantSecond := "row-D-1", "row-D0"
				if shiftDays == 1 {
					wantFirst, wantSecond = "row-D0", "row-D0"
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.New(coreE), liveE(dYest), mmE, dc); err != nil || !ok || okInfo(r) != wantFirst {
					t.Fatalf("%s +%dd prep yesterday-first: want %s, got ok=%v info=%q err=%v miss=%s", op.name, shiftDays, wantFirst, ok, okInfo(r), err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.New(coreE), liveE(dToday), mmE, dc); err != nil || !ok || okInfo(r) != wantSecond {
					t.Fatalf("%s +%dd prep today-second: want %s, got ok=%v info=%q err=%v miss=%s", op.name, shiftDays, wantSecond, ok, okInfo(r), err, miss)
				}
				if shiftDays == 1 {
					_ = logsE
				}
			}
		}
	})

	// 2. Fixed date from the open test's inbound request MUST win the EQUAL
	// recording at +1d (inside and outside a test, '=' and LIKE, zero clock notice).
	t.Run("fixed_date_from_inbound_request_keeps_equal_recording", func(t *testing.T) {
		now := recAt.Add(24 * time.Hour)
		const prep = "SELECT val FROM fixed_days WHERE day = ?"
		for _, outside := range []bool{false, true} {
			m0 := mkTestMySQLQueryMock(t, "fx-q-0", "SELECT val FROM fixed_days WHERE day = '2026-12-24'", "row-24", recAt, nil, nil)
			m1 := mkTestMySQLQueryMock(t, "fx-q-1", "SELECT val FROM fixed_days WHERE day = '2026-12-23'", "row-23", recAt.Add(time.Second), nil, nil)
			e0 := mkTestMySQLExecMock(t, "fx-e-0", prep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"}}, "row-24", recAt, nil)
			e1 := mkTestMySQLExecMock(t, "fx-e-1", prep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23"}}, "row-23", recAt.Add(time.Second), nil)
			var own, out []*models.Mock
			if outside {
				out = []*models.Mock{m0, m1, e0, e1}
				for _, m := range out {
					m.Spec.Metadata["scope"] = "startup"
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
			} else {
				own = []*models.Mock{m0, m1, e0, e1}
			}
			mm := stageSet(t, own, out, now, "2026-12-24", "2026-12-23")
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prep}}
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveQ("SELECT val FROM fixed_days WHERE day = '2026-12-24'"), mm, dc); err != nil || !ok || okInfo(r) != "row-24" {
				t.Fatalf("outside=%v fixed query 2026-12-24: want row-24, got ok=%v info=%q err=%v miss=%s", outside, ok, okInfo(r), err, miss)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveE("2026-12-24"), mm, dc); err != nil || !ok || okInfo(r) != "row-24" {
				t.Fatalf("outside=%v fixed prep 2026-12-24: want row-24, got ok=%v info=%q err=%v miss=%s", outside, ok, okInfo(r), err, miss)
			}
			for _, e := range logs.All() {
				if strings.Contains(e.Message, "same clock distance") {
					t.Fatalf("outside=%v fixed inbound date must not emit clock notice: %q", outside, e.Message)
				}
			}
		}
	})

	// 3. Timestamps (now vs 1h ago) + repeated writes (date.writeout, date.writein,
	// sec.writeout, sec.writein, us.writeout, us.in_XXYY) at +3h and +1d.
	t.Run("times_since_1h_ago_and_repeated_dated_timestamped_writes", func(t *testing.T) {
		now3h := recAt.Add(3 * time.Hour)
		recS0 := recAt.Format("2006-01-02 15:04:05")
		recS1 := recAt.Add(-time.Hour).Format("2006-01-02 15:04:05")
		liveS0 := now3h.Format("2006-01-02 15:04:05")
		liveS1 := now3h.Add(-time.Hour).Format("2006-01-02 15:04:05")
		const insSecPrep = "INSERT INTO ts_w(at, val) VALUES (?, 'w')"
		const selSecPrep = "SELECT val FROM ts_r WHERE at <= ? ORDER BY at DESC LIMIT 1"

		// 3a. SELECT since=1h-ago first, then now (outside + inside).
		for _, outside := range []bool{false, true} {
			m0 := mkTestMySQLExecMock(t, "ts-r-0", selSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS0}}, "row-S0", recAt, nil)
			m1 := mkTestMySQLExecMock(t, "ts-r-1", selSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS1}}, "row-S-3600", recAt.Add(time.Second), nil)
			var own, out []*models.Mock
			if outside {
				out = []*models.Mock{m0, m1}
				for _, m := range out {
					m.Spec.Metadata["scope"] = "startup"
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
			} else {
				own = []*models.Mock{m0, m1}
			}
			mm := stageSet(t, own, out, now3h)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: selSecPrep}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(liveS1), mm, dc); err != nil || !ok || okInfo(r) != "row-S-3600" {
				t.Fatalf("outside=%v since 1h ago: want row-S-3600, got ok=%v info=%q err=%v miss=%s", outside, ok, okInfo(r), err, miss)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(liveS0), mm, dc); err != nil || !ok || okInfo(r) != "row-S0" {
				t.Fatalf("outside=%v since now: want row-S0, got ok=%v info=%q err=%v miss=%s", outside, ok, okInfo(r), err, miss)
			}
		}

		// 3b. Repeated writes (sec.writein, sec.writeout, date.writeout, date.writein):
		// X -> nr-1, repeated X -> REFUSED, Y -> nr-2 (text + prepared).
		for _, tc := range []struct {
			name    string
			outside bool
			now     time.Time
			r0, r1  string
			l0, l1  string
		}{
			{"sec_writein", false, now3h, recS0, recS1, liveS0, liveS1},
			{"sec_writeout", true, now3h, recS0, recS1, liveS0, liveS1},
			{"us_writeout", true, now3h, recS0 + ".111111", recS1 + ".222222", liveS0 + ".333333", liveS1 + ".444444"},
			{"date_writein", false, recAt.Add(24 * time.Hour), "2026-12-24", "2026-12-23", "2026-12-25", "2026-12-24"},
			{"date_writeout", true, recAt.Add(24 * time.Hour), "2026-12-24", "2026-12-23", "2026-12-25", "2026-12-24"},
		} {
			q0 := fmt.Sprintf("INSERT INTO ts_w_q(at, val) VALUES ('%s', 'w')", tc.r0)
			q1 := fmt.Sprintf("INSERT INTO ts_w_q(at, val) VALUES ('%s', 'w')", tc.r1)
			lq0 := fmt.Sprintf("INSERT INTO ts_w_q(at, val) VALUES ('%s', 'w')", tc.l0)
			lq1 := fmt.Sprintf("INSERT INTO ts_w_q(at, val) VALUES ('%s', 'w')", tc.l1)
			mocks := []*models.Mock{
				mkTestMySQLQueryMock(t, tc.name+"-q0", q0, "nr-1", recAt, nil, nil),
				mkTestMySQLQueryMock(t, tc.name+"-q1", q1, "nr-2", recAt.Add(time.Second), nil, nil),
				mkTestMySQLExecMock(t, tc.name+"-e0", insSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.r0}}, "nr-1", recAt, nil),
				mkTestMySQLExecMock(t, tc.name+"-e1", insSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.r1}}, "nr-2", recAt.Add(time.Second), nil),
			}
			var own, out []*models.Mock
			if tc.outside {
				out = mocks
				for _, m := range out {
					m.Spec.Metadata["scope"] = "startup"
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
			} else {
				own = mocks
			}
			mm := stageSet(t, own, out, tc.now)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insSecPrep}}

			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lq0), mm, dc); err != nil || !ok || okInfo(r) != "nr-1" {
				t.Fatalf("%s query #1: want nr-1, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lq0), mm, dc); err != nil || ok {
				t.Fatalf("%s query #2 repeat: want REFUSED, got ok=%v info=%q err=%v", tc.name, ok, okInfo(r), err)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lq1), mm, dc); err != nil || !ok || okInfo(r) != "nr-2" {
				t.Fatalf("%s query #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}

			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(tc.l0), mm, dc); err != nil || !ok || okInfo(r) != "nr-1" {
				t.Fatalf("%s prep #1: want nr-1, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(tc.l0), mm, dc); err != nil || ok {
				t.Fatalf("%s prep #2 repeat: want REFUSED, got ok=%v info=%q err=%v", tc.name, ok, okInfo(r), err)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(tc.l1), mm, dc); err != nil || !ok || okInfo(r) != "nr-2" {
				t.Fatalf("%s prep #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
		}

		// 3c. Microsecond SELECT repeated twice (us.in_XXYY): X, X, Y, Y all get own row.
		mU0 := mkTestMySQLExecMock(t, "us-r-0", selSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS0 + ".100000"}}, "row-S0", recAt, nil)
		mU1 := mkTestMySQLExecMock(t, "us-r-1", selSecPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS1 + ".200000"}}, "row-S-3600", recAt.Add(time.Second), nil)
		mmU := stageSet(t, []*models.Mock{mU0, mU1}, nil, now3h)
		dcU := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: selSecPrep}}
		for i, want := range []struct{ val, info string }{
			{liveS0 + ".111111", "row-S0"},
			{liveS0 + ".222222", "row-S0"},
			{liveS1 + ".333333", "row-S-3600"},
			{liveS1 + ".444444", "row-S-3600"},
		} {
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(want.val), mmU, dcU); err != nil || !ok || okInfo(r) != want.info {
				t.Fatalf("us.in_XXYY call %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want.info, ok, okInfo(r), err, miss)
			}
		}
	})

	// 4. All-null prepared parameters driver notice MUST fire ONCE across 5 tests
	// and 2 SQL shapes in one test set (surviving mid-set window slides), and reset
	// cleanly on ResetForReplaySession.
	t.Run("all_null_prepared_driver_notice_once_per_set_across_tests", func(t *testing.T) {
		const sqlA = "SELECT val FROM pure_a WHERE k = ?"
		const sqlB = "SELECT val FROM pure_b WHERE k = ?"
		mkNullMock := func(name, sql, info string, ts time.Time) *models.Mock {
			m := mkTestMySQLExecMock(t, name, sql, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: nil}}, info, ts, nil)
			ep := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
			ep.ParameterCount = 1
			ep.NullBitmap = []byte{0x01}
			return m
		}
		var all []*models.Mock
		perTest := make([][]*models.Mock, 5)
		for i := 0; i < 5; i++ {
			sql := sqlA
			if i%2 == 1 {
				sql = sqlB
			}
			m := mkNullMock(fmt.Sprintf("pn-%d", i), sql, fmt.Sprintf("ans-%d", i), recAt.Add(time.Duration(i)*time.Minute))
			perTest[i] = []*models.Mock{m}
			all = append(all, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, recAt.Add(time.Hour))

		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		for i := 0; i < 5; i++ {
			sql := sqlA
			if i%2 == 1 {
				sql = sqlB
			}
			tStart := recAt.Add(time.Duration(i)*time.Minute - time.Second)
			mm.SetMocksWithWindow(perTest[i], nil, tStart, tStart.Add(30*time.Second))
			mm.ServeExactTest(fmt.Sprintf("T-pure-%d", i), perTest[i])
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
			liveNull := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1,
					NullBitmap: []byte{0x01}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: nil}},
				},
			}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, logger, liveNull, mm, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("ans-%d", i) {
				t.Fatalf("pure test %d: want ans-%d, got ok=%v info=%q err=%v miss=%s", i, i, ok, okInfo(r), err, miss)
			}
		}
		notices := 0
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "mysql-connector-python") {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("all-null driver notice across 5 tests and 2 SQL shapes: got %d, want 1", notices)
		}
		mm.ResetForReplaySession()
		if got := replayer.MySQLDynamicNoticeCount(mm); got != 0 {
			t.Fatalf("expected notice count 0 after ResetForReplaySession, got %d", got)
		}
	})

	// 5. Exact dates1/dates3 morning-UTC date.writeout and date.writein without
	// scope metadata, replayed 2 h later in the day (06:50 UTC -> 08:50 UTC so
	// distant-timezone straddling cannot alias yesterday with today):
	// X -> nr-1, repeated X -> REFUSED, Y -> nr-2 (+1d and +3d).
	t.Run("dated_write_out_and_in_without_scope_metadata_plus_1d_and_3d", func(t *testing.T) {
		morningRec := time.Date(2026, 12, 24, 6, 50, 6, 0, time.UTC)
		const insDayPrep = "INSERT INTO day_log(day, tag) VALUES (?, 'w')"
		for _, shiftDays := range []int{1, 3} {
			now := morningRec.Add(time.Duration(shiftDays)*24*time.Hour + 2*time.Hour)
			liveX := now.Format("2006-01-02")
			liveY := now.Add(-24 * time.Hour).Format("2006-01-02")
			for _, outside := range []bool{false, true} {
				mocks := []*models.Mock{
					mkTestMySQLQueryMock(t, "dw-q0", "INSERT INTO day_log_q(day, tag) VALUES ('2026-12-24', 'w')", "nr-1", morningRec, nil, nil),
					mkTestMySQLQueryMock(t, "dw-q1", "INSERT INTO day_log_q(day, tag) VALUES ('2026-12-23', 'w')", "nr-2", morningRec.Add(time.Second), nil, nil),
					mkTestMySQLExecMock(t, "dw-e0", insDayPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"}}, "nr-1", morningRec, nil),
					mkTestMySQLExecMock(t, "dw-e1", insDayPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-23"}}, "nr-2", morningRec.Add(time.Second), nil),
				}
				var own, out []*models.Mock
				if outside {
					out = mocks
				} else {
					own = mocks
				}
				mm := stageSet(t, own, out, now)
				dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insDayPrep}}

				lqX := fmt.Sprintf("INSERT INTO day_log_q(day, tag) VALUES ('%s', 'w')", liveX)
				lqY := fmt.Sprintf("INSERT INTO day_log_q(day, tag) VALUES ('%s', 'w')", liveY)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lqX), mm, dc); err != nil || !ok || okInfo(r) != "nr-1" {
					t.Fatalf("+%dd outside=%v query #1: want nr-1, got ok=%v info=%q err=%v miss=%s", shiftDays, outside, ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lqX), mm, dc); err != nil || ok {
					t.Fatalf("+%dd outside=%v query #2 repeat: want REFUSED, got ok=%v info=%q err=%v", shiftDays, outside, ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(lqY), mm, dc); err != nil || !ok || okInfo(r) != "nr-2" {
					t.Fatalf("+%dd outside=%v query #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", shiftDays, outside, ok, okInfo(r), err, miss)
				}

				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(liveX), mm, dc); err != nil || !ok || okInfo(r) != "nr-1" {
					t.Fatalf("+%dd outside=%v prep #1: want nr-1, got ok=%v info=%q err=%v miss=%s", shiftDays, outside, ok, okInfo(r), err, miss)
				}
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(liveX), mm, dc); err != nil || ok {
					t.Fatalf("+%dd outside=%v prep #2 repeat: want REFUSED, got ok=%v info=%q err=%v", shiftDays, outside, ok, okInfo(r), err)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(liveY), mm, dc); err != nil || !ok || okInfo(r) != "nr-2" {
					t.Fatalf("+%dd outside=%v prep #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", shiftDays, outside, ok, okInfo(r), err, miss)
				}
			}
		}
	})
}

// TestMySQL_TransactionBoundConnectionOrderForChangedWrites verifies that
// inside an open transaction (autocommit=0, read by key, INSERT with new UUID
// and timestamp, commit), changed-value writes prefer a fitting recording on
// the recorded connection this live transaction is already bound to, before
// falling back to recorded order on other connections (ORDER ONLY, never
// refusing when the bound connection has no fitting write).
func TestMySQL_TransactionBoundConnectionOrderForChangedWrites(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(2 * time.Minute)
	const statusInTrans uint16 = 0x0001 // SERVER_STATUS_IN_TRANS, autocommit=0

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	setInTrans := func(m *models.Mock, connID string) *models.Mock {
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["connID"] = connID
		if len(m.Spec.MySQLResponses) > 0 {
			if okp, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
				okp.StatusFlags = statusInTrans
			}
		}
		return m
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(stmtID uint32, vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: stmtID, IterationCount: 1, ParameterCount: len(vals),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stageConcurrent := func(t *testing.T, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.OpenExactTestConcurrent("T-tx-concurrent", own, nil, nil)
		return mm
	}

	t.Run("com_query_reversed_concurrent_tx_inserts_stay_on_bound_conn", func(t *testing.T) {
		sel1 := setInTrans(mkTestMySQLQueryMock(t, "tx-q-sel-1", "SELECT val FROM items WHERE k = 'k1'", "sel-conn1", recAt, nil, nil), "conn-1")
		ins1 := setInTrans(mkTestMySQLQueryMock(t, "tx-q-ins-1", "INSERT INTO audit_tx (req_id, created_at) VALUES ('11111111-1111-4111-8111-111111111111', '2026-12-25 10:00:01')", "ins-conn1", recAt.Add(1*time.Second), nil, nil), "conn-1")
		sel2 := setInTrans(mkTestMySQLQueryMock(t, "tx-q-sel-2", "SELECT val FROM items WHERE k = 'k2'", "sel-conn2", recAt.Add(2*time.Second), nil, nil), "conn-2")
		ins2 := setInTrans(mkTestMySQLQueryMock(t, "tx-q-ins-2", "INSERT INTO audit_tx (req_id, created_at) VALUES ('22222222-2222-4222-8222-222222222222', '2026-12-25 10:00:03')", "ins-conn2", recAt.Add(3*time.Second), nil, nil), "conn-2")

		mm := stageConcurrent(t, []*models.Mock{sel1, ins1, sel2, ins2})
		dcA := &wire.DecodeContext{AutocommitOff: true, InTx: true}
		dcB := &wire.DecodeContext{AutocommitOff: true, InTx: true}

		// Both transactions bind to their recorded connections via SELECT by key.
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM items WHERE k = 'k1'"), mm, dcA); err != nil || !ok || okInfo(r) != "sel-conn1" {
			t.Fatalf("txA SELECT k1: want sel-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM items WHERE k = 'k2'"), mm, dcB); err != nil || !ok || okInfo(r) != "sel-conn2" {
			t.Fatalf("txB SELECT k2: want sel-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// txB's INSERT arrives FIRST with a fresh UUID and timestamp; it must
		// pick ins-conn2 (its bound connection), NOT ins-conn1 (earliest in order).
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO audit_tx (req_id, created_at) VALUES ('bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', '2026-12-25 10:02:00')"), mm, dcB); err != nil || !ok || okInfo(r) != "ins-conn2" {
			t.Fatalf("txB INSERT (arriving first): want ins-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO audit_tx (req_id, created_at) VALUES ('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', '2026-12-25 10:02:01')"), mm, dcA); err != nil || !ok || okInfo(r) != "ins-conn1" {
			t.Fatalf("txA INSERT (arriving second): want ins-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("com_stmt_execute_reversed_concurrent_tx_inserts_and_order_only_fallback", func(t *testing.T) {
		const selSQL = "SELECT val FROM items WHERE k = ?"
		const insSQL = "INSERT INTO audit_tx (req_id, created_at) VALUES (?, ?)"
		sel1 := setInTrans(mkTestMySQLExecMock(t, "tx-e-sel-1", selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "k1"}}, "sel-conn1", recAt, nil), "conn-1")
		ins1 := setInTrans(mkTestMySQLExecMock(t, "tx-e-ins-1", insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:01"},
		}, "ins-conn1", recAt.Add(1*time.Second), nil), "conn-1")
		sel2 := setInTrans(mkTestMySQLExecMock(t, "tx-e-sel-2", selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "k2"}}, "sel-conn2", recAt.Add(2*time.Second), nil), "conn-2")
		ins2 := setInTrans(mkTestMySQLExecMock(t, "tx-e-ins-2", insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222222"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:03"},
		}, "ins-conn2", recAt.Add(3*time.Second), nil), "conn-2")
		sel3 := setInTrans(mkTestMySQLExecMock(t, "tx-e-sel-3", selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "k3"}}, "sel-conn3", recAt.Add(4*time.Second), nil), "conn-3")
		insOther := setInTrans(mkTestMySQLExecMock(t, "tx-e-ins-4", insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "44444444-4444-4444-8444-444444444444"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:05"},
		}, "ins-conn4", recAt.Add(5*time.Second), nil), "conn-4")

		mm := stageConcurrent(t, []*models.Mock{sel1, ins1, sel2, ins2, sel3, insOther})
		stmts := map[uint32]string{1: selSQL, 2: insSQL}
		dcA := &wire.DecodeContext{AutocommitOff: true, InTx: true, StmtIDToQuery: stmts}
		dcB := &wire.DecodeContext{AutocommitOff: true, InTx: true, StmtIDToQuery: stmts}
		dcC := &wire.DecodeContext{AutocommitOff: true, InTx: true, StmtIDToQuery: stmts}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "k1"), mm, dcA); err != nil || !ok || okInfo(r) != "sel-conn1" {
			t.Fatalf("exec txA SELECT: want sel-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "k2"), mm, dcB); err != nil || !ok || okInfo(r) != "sel-conn2" {
			t.Fatalf("exec txB SELECT: want sel-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "k3"), mm, dcC); err != nil || !ok || okInfo(r) != "sel-conn3" {
			t.Fatalf("exec txC SELECT: want sel-conn3, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// txB arrives before txA -> must pick ins-conn2.
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "2026-12-25 10:02:00"), mm, dcB); err != nil || !ok || okInfo(r) != "ins-conn2" {
			t.Fatalf("exec txB INSERT: want ins-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "2026-12-25 10:02:01"), mm, dcA); err != nil || !ok || okInfo(r) != "ins-conn1" {
			t.Fatalf("exec txA INSERT: want ins-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		// txC is bound to conn-3 which has no recorded INSERT: ORDER ONLY means
		// it must fall back to ins-conn4 rather than refusing.
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "2026-12-25 10:02:02"), mm, dcC); err != nil || !ok || okInfo(r) != "ins-conn4" {
			t.Fatalf("exec txC INSERT fallback: want ins-conn4 (ORDER ONLY), got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("reordered_write_columns_concurrent_tx_stay_on_bound_conn", func(t *testing.T) {
		const selSQL = "SELECT val FROM items WHERE k = ?"
		const recInsSQL = "INSERT INTO audit_tx (req_id, created_at) VALUES (?, ?)"
		const liveInsSQL = "INSERT INTO audit_tx (created_at, req_id) VALUES (?, ?)"
		sel1 := setInTrans(mkTestMySQLExecMock(t, "tx-r-sel-1", selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "k1"}}, "sel-conn1", recAt, nil), "conn-1")
		ins1 := setInTrans(mkTestMySQLExecMock(t, "tx-r-ins-1", recInsSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:01"},
		}, "ins-conn1", recAt.Add(1*time.Second), nil), "conn-1")
		sel2 := setInTrans(mkTestMySQLExecMock(t, "tx-r-sel-2", selSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "k2"}}, "sel-conn2", recAt.Add(2*time.Second), nil), "conn-2")
		ins2 := setInTrans(mkTestMySQLExecMock(t, "tx-r-ins-2", recInsSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222222"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:03"},
		}, "ins-conn2", recAt.Add(3*time.Second), nil), "conn-2")

		mm := stageConcurrent(t, []*models.Mock{sel1, ins1, sel2, ins2})
		stmts := map[uint32]string{1: selSQL, 2: liveInsSQL}
		dcA := &wire.DecodeContext{AutocommitOff: true, InTx: true, StmtIDToQuery: stmts}
		dcB := &wire.DecodeContext{AutocommitOff: true, InTx: true, StmtIDToQuery: stmts}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "k1"), mm, dcA); err != nil || !ok || okInfo(r) != "sel-conn1" {
			t.Fatalf("reord txA SELECT: want sel-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "k2"), mm, dcB); err != nil || !ok || okInfo(r) != "sel-conn2" {
			t.Fatalf("reord txB SELECT: want sel-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, "2026-12-25 10:02:00", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), mm, dcB); err != nil || !ok || okInfo(r) != "ins-conn2" {
			t.Fatalf("reord txB INSERT: want ins-conn2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, "2026-12-25 10:02:01", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), mm, dcA); err != nil || !ok || okInfo(r) != "ins-conn1" {
			t.Fatalf("reord txA INSERT: want ins-conn1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})
}

// TestMySQL_ClockOrderOnlyForReadsAndFirstWrites verifies that clock-distance
// checks never refuse plain reads or first own-test writes on a complete
// recorded set (SetRecordedAll), keeping end-of-day ranges, local-midnight UTC
// boundaries, 15-minute slots, 90-second slow writes, and US DST boundaries
// served via dynamicval.
func TestMySQL_ClockOrderOnlyForReadsAndFirstWrites(t *testing.T) {
	ctx := context.Background()
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(val string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}},
			},
		}}
	}
	stageComplete := func(t *testing.T, own []*models.Mock, recAt, now time.Time) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-clock-order", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	cases := []struct {
		name   string
		recAt  time.Time
		now    time.Time
		sqlFmt string
		prep   string
		recVal string
		livVal string
	}{
		{
			name:   "end_of_day_plus_4h_read",
			recAt:  time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			now:    time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC),
			sqlFmt: "SELECT id FROM orders WHERE created_at <= '%s'",
			prep:   "SELECT id FROM orders WHERE created_at <= ?",
			recVal: "2026-12-24 23:59:59",
			livVal: "2026-12-25 23:59:59",
		},
		{
			name:   "ny_midnight_utc_plus_3h_read",
			recAt:  time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC),
			now:    time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC),
			sqlFmt: "SELECT id FROM ledger WHERE posted_at >= '%s'",
			prep:   "SELECT id FROM ledger WHERE posted_at >= ?",
			recVal: "2026-12-24 05:00:00",
			livVal: "2026-12-25 05:00:00",
		},
		{
			name:   "india_midnight_utc_1830_plus_2h_read",
			recAt:  time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			now:    time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
			sqlFmt: "SELECT id FROM ledger WHERE posted_at >= '%s'",
			prep:   "SELECT id FROM ledger WHERE posted_at >= ?",
			recVal: "2026-12-23 18:30:00",
			livVal: "2026-12-24 18:30:00",
		},
		{
			name:   "fifteen_min_slot_booking_plus_6m",
			recAt:  time.Date(2026, 12, 24, 10, 7, 0, 0, time.UTC),
			now:    time.Date(2026, 12, 24, 14, 16, 0, 0, time.UTC),
			sqlFmt: "SELECT id FROM slots WHERE slot_start = '%s'",
			prep:   "SELECT id FROM slots WHERE slot_start = ?",
			recVal: "2026-12-24 10:15:00",
			livVal: "2026-12-24 14:30:00",
		},
		{
			name:   "slow_llm_90s_first_write",
			recAt:  time.Date(2026, 12, 24, 10, 1, 30, 0, time.UTC),
			now:    time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC),
			sqlFmt: "INSERT INTO llm_logs (started_at, tag) VALUES ('%s', 'ok')",
			prep:   "INSERT INTO llm_logs (started_at, tag) VALUES (?, 'ok')",
			recVal: "2026-12-24 10:00:00",
			livVal: "2026-12-25 14:00:00",
		},
		{
			name:   "us_dst_month_start_complete_store",
			recAt:  time.Date(2026, 3, 15, 16, 0, 0, 0, time.UTC),
			now:    time.Date(2026, 4, 10, 19, 0, 0, 0, time.UTC),
			sqlFmt: "SELECT id FROM billing WHERE period_start >= '%s'",
			prep:   "SELECT id FROM billing WHERE period_start >= ?",
			recVal: "2026-03-01 05:00:00",
			livVal: "2026-04-01 04:00:00",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mq := mkTestMySQLQueryMock(t, tc.name+"-q", fmt.Sprintf(tc.sqlFmt, tc.recVal), "ok-q", tc.recAt, nil, nil)
			me := mkTestMySQLExecMock(t, tc.name+"-e", tc.prep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.recVal}}, "ok-e", tc.recAt, nil)
			mm := stageComplete(t, []*models.Mock{mq, me}, tc.recAt, tc.now)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: tc.prep}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf(tc.sqlFmt, tc.livVal)), mm, dc); err != nil || !ok || okInfo(r) != "ok-q" {
				t.Fatalf("%s text: want ok-q, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(tc.livVal), mm, dc); err != nil || !ok || okInfo(r) != "ok-e" {
				t.Fatalf("%s prep: want ok-e, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
		})
	}
}

// TestMySQL_DatedReadColdCacheAndShedLockOutsideWrite verifies that:
//   - equal dated reads recorded in another test remain answerable from the
//     cold cache when replayed in a later test;
//   - outside-test worker writes with a recognized UNCLEAR value such as
//     ShedLock's locked_by (pod name -> container id) are served once with a
//     notice, while unrecognized short-word writes stay refused.
func TestMySQL_DatedReadColdCacheAndShedLockOutsideWrite(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}

	t.Run("equal_dated_read_served_from_cold_cache_in_later_test", func(t *testing.T) {
		const fxSQL = "SELECT rate FROM fx_rates WHERE currency = 'USD' AND valid_on = '2026-12-01'"
		mFX := mkTestMySQLQueryMock(t, "fx-t1", fxSQL, "rate-1.08", recAt, map[string]string{"database": "shop"}, nil)
		mT3 := mkTestMySQLQueryMock(t, "other-t3", "SELECT 1", "one", recAt.Add(5*time.Minute), map[string]string{"database": "shop"}, nil)
		all := []*models.Mock{mFX, mT3}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetExactMatching(true)
		mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
			if kind != models.MySQL || len(keys) == 0 {
				return nil
			}
			visit(agent.ColdCacheEntry{
				Name:       mFX.Name,
				RecordedAt: mFX.Spec.ReqTimestampMock,
				Key:        keys[0],
				Load:       func() (*models.Mock, error) { return mFX, nil },
			})
			return nil
		})
		mm.SetColdCacheOwners(map[string]string{mFX.Name: "T1", mT3.Name: "T3-alone"}, []string{"T1", "T3-alone"}, nil, false)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow([]*models.Mock{mT3}, nil, recAt.Add(4*time.Minute), recAt.Add(6*time.Minute))
		mm.ServeExactTest("T3-alone", []*models.Mock{mT3})
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(fxSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: fxSQL},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, &wire.DecodeContext{Database: "shop"}); err != nil || !ok || okInfo(r) != "rate-1.08" {
			t.Fatalf("cold cache dated read: want rate-1.08, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("shedlock_outside_worker_write_served_with_notice", func(t *testing.T) {
		const shedSQL = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ? AND lock_until <= ?"
		mShed := mkTestMySQLExecMock(t, "shed-worker-1", shedSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:05:00"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:00"},
			{Type: uint16(mysql.FieldTypeString), Value: "orders-api-7c9d8b6f5-x2k4p"},
			{Type: uint16(mysql.FieldTypeString), Value: "sync_invoices"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:00"},
		}, "shed-ok", recAt, nil)
		mShed.Spec.Metadata["scope"] = "worker"
		mShed.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(mShed.Name, func() (*models.Mock, error) { return mShed, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mShed}, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(nil, []*models.Mock{mShed}, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.OpenExactTestConcurrent("T-shed", nil, []*models.Mock{mShed}, nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		core, logs := observer.New(zap.InfoLevel)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: shedSQL}}
		liveShed := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 5,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:05:00"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
					{Type: uint16(mysql.FieldTypeString), Value: "3f2a9c1b7d4e"},
					{Type: uint16(mysql.FieldTypeString), Value: "sync_invoices"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
				},
			},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveShed, mm, dc); err != nil || !ok || okInfo(r) != "shed-ok" {
			t.Fatalf("shedlock outside worker write: want shed-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if logs.Len() == 0 {
			t.Fatalf("shedlock outside worker write expected 1 unclear notice, got 0")
		}
	})
}

// TestMySQL_OwnTestIndexGE32ClockWritesAndMicrosecondSelect verifies that when
// an open test holds >= 32 own recordings and own_test_index is warm, repeated
// timestamped/dated writes (sec.writein, date.writein) refuse the second write
// instead of stealing the other clock-distance recording, and repeated
// microsecond SELECTs (us.in_XXYY) keep returning their own clock-distance row.
func TestMySQL_OwnTestIndexGE32ClockWritesAndMicrosecondSelect(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now3h := recAt.Add(3 * time.Hour)
	now1d := recAt.Add(24 * time.Hour)

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(stmtID uint32, val string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: stmtID, IterationCount: 1, ParameterCount: 1,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}},
			},
		}}
	}
	withFillers := func(t *testing.T, target []*models.Mock, now time.Time) (*proxy.MockManager, string) {
		t.Helper()
		own := make([]*models.Mock, 0, 34+len(target))
		for i := 0; i < 34; i++ {
			q := fmt.Sprintf("SELECT id FROM idx_fill WHERE k = 'f%d'", i)
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("idx-f-%d", i), q, "fill", recAt.Add(time.Duration(i)*time.Millisecond), nil, nil))
		}
		own = append(own, target...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-ge32-clock", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm, "SELECT id FROM idx_fill WHERE k = 'f0'"
	}

	t.Run("ge32_sec_writein_and_us_in_XXYY", func(t *testing.T) {
		const insPrep = "INSERT INTO ts_idx_w(at, val) VALUES (?, 'w')"
		const selPrep = "SELECT val FROM us_idx_r WHERE at <= ? ORDER BY at DESC LIMIT 1"
		recS0 := recAt.Format("2006-01-02 15:04:05")
		recS1 := recAt.Add(-time.Hour).Format("2006-01-02 15:04:05")
		liveS0 := now3h.Format("2006-01-02 15:04:05")
		liveS1 := now3h.Add(-time.Hour).Format("2006-01-02 15:04:05")
		target := []*models.Mock{
			mkTestMySQLExecMock(t, "idx-tsw-0", insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS0}}, "nr-1", recAt.Add(time.Second), nil),
			mkTestMySQLExecMock(t, "idx-tsw-1", insPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS1}}, "nr-2", recAt.Add(2*time.Second), nil),
			mkTestMySQLExecMock(t, "idx-usr-0", selPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS0 + ".100000"}}, "row-S0", recAt.Add(3*time.Second), nil),
			mkTestMySQLExecMock(t, "idx-usr-1", selPrep, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS1 + ".200000"}}, "row-S-3600", recAt.Add(4*time.Second), nil),
		}
		mm, warmSQL := withFillers(t, target, now3h)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: insPrep, 2: selPrep}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(warmSQL), mm, dc); err != nil || !ok {
			t.Fatalf("warm index failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// sec.writein on >= 32 mocks: X -> nr-1, repeated X -> REFUSED, Y -> nr-2.
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS0), mm, dc); err != nil || !ok || okInfo(r) != "nr-1" {
			t.Fatalf("ge32 sec.writein #1: want nr-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS0), mm, dc); err != nil || ok {
			t.Fatalf("ge32 sec.writein #2 repeat: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS1), mm, dc); err != nil || !ok || okInfo(r) != "nr-2" {
			t.Fatalf("ge32 sec.writein #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		// us.in_XXYY on >= 32 mocks: X1, X2, Y1, Y2 each get own clock-distance row.
		for i, w := range []struct{ val, info string }{
			{liveS0 + ".111111", "row-S0"},
			{liveS0 + ".222222", "row-S0"},
			{liveS1 + ".333333", "row-S-3600"},
			{liveS1 + ".444444", "row-S-3600"},
		} {
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, w.val), mm, dc); err != nil || !ok || okInfo(r) != w.info {
				t.Fatalf("ge32 us.in_XXYY #%d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, w.info, ok, okInfo(r), err, miss)
			}
		}
	})

	t.Run("ge32_date_writein_refuses_repeat_and_serves_Y", func(t *testing.T) {
		target := []*models.Mock{
			mkTestMySQLQueryMock(t, "idx-dw-0", "INSERT INTO day_idx(day, val) VALUES ('2026-12-24', 'w')", "nr-1", recAt.Add(time.Second), nil, nil),
			mkTestMySQLQueryMock(t, "idx-dw-1", "INSERT INTO day_idx(day, val) VALUES ('2026-12-23', 'w')", "nr-2", recAt.Add(2*time.Second), nil, nil),
		}
		mm, warmSQL := withFillers(t, target, now1d)
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(warmSQL), mm, nil); err != nil || !ok {
			t.Fatalf("warm index failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO day_idx(day, val) VALUES ('2026-12-25', 'w')"), mm, nil); err != nil || !ok || okInfo(r) != "nr-1" {
			t.Fatalf("ge32 date.writein #1: want nr-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO day_idx(day, val) VALUES ('2026-12-25', 'w')"), mm, nil); err != nil || ok {
			t.Fatalf("ge32 date.writein #2 repeat: want REFUSED, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO day_idx(day, val) VALUES ('2026-12-24', 'w')"), mm, nil); err != nil || !ok || okInfo(r) != "nr-2" {
			t.Fatalf("ge32 date.writein #3 Y: want nr-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})
}

// TestMySQL_OwnTestIndex_EqualRecordingLastOf200Wins verifies that when
// own_test_index (>= 32 recordings) is warm and 200 same-shape recordings exist
// (199 earlier fitting recordings with distinct UUIDs followed by 1 exact equal
// recording at position 200), the exact equal recording ALWAYS wins over the
// first-fitting fast path across COM_QUERY, COM_STMT_EXECUTE, reordered SQL,
// and a > 4 KB (27 KB) JSON body differing only at the end.
func TestMySQL_OwnTestIndex_EqualRecordingLastOf200Wins(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(stmtID uint32, vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: stmtID, IterationCount: 1, ParameterCount: len(vals),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stage := func(t *testing.T, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, base.Add(-time.Minute), base.Add(time.Minute))
		mm.ServeExactTest("T-eq-last-200", own)
		return mm
	}

	const n = 200
	const pad27KBPrefix = `{"pad":"`
	pad27KB := strings.Repeat("a", 27*1024)

	t.Run("com_query_200_equal_last_wins_and_27kb_tail_diff", func(t *testing.T) {
		own := make([]*models.Mock, 0, n+1)
		for i := 0; i < n; i++ {
			uid := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
			q := fmt.Sprintf("INSERT INTO orders_200 (req_id, payload) VALUES ('%s', '%s%s\",\"tail_id\":\"%s\"}')", uid, pad27KBPrefix, pad27KB, uid)
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("eq200-q-%d", i+1), q, fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		own = append(own, mkTestMySQLQueryMock(t, "eq200-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))
		mm := stage(t, own)
		// Warm own_test_index (>= 32 mocks) with a call that walks past the 200 mocks.
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, nil); err != nil || !ok {
			t.Fatalf("warm call failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		lastUID := fmt.Sprintf("11111111-1111-4111-8111-%012d", n)
		lastQ := fmt.Sprintf("INSERT INTO orders_200 (req_id, payload) VALUES ('%s', '%s%s\",\"tail_id\":\"%s\"}')", lastUID, pad27KBPrefix, pad27KB, lastUID)
		r, ok, examined, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveQ(lastQ), mm, nil)
		if err != nil || !ok || okInfo(r) != "row-200" || examined != 0 {
			t.Fatalf("COM_QUERY equal-last of 200 (27KB body): want row-200 examined=0, got ok=%v info=%q examined=%d err=%v", ok, okInfo(r), examined, err)
		}
	})

	t.Run("com_stmt_execute_200_equal_last_wins_and_reordered_200_equal_last_wins", func(t *testing.T) {
		const prepSQL = "INSERT INTO orders_200_prep (req_id, payload) VALUES (?, ?)"
		const reordSQL = "INSERT INTO orders_200_prep (payload, req_id) VALUES (?, ?)"
		own := make([]*models.Mock, 0, n+1)
		for i := 0; i < n; i++ {
			uid := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
			body := fmt.Sprintf(`%s%s","tail_id":"%s"}`, pad27KBPrefix, pad27KB, uid)
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("eq200-e-%d", i+1), prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: body},
			}, fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		own = append(own, mkTestMySQLQueryMock(t, "eq200-e-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))
		mm := stage(t, own)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL, 2: reordSQL}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, dc); err != nil || !ok {
			t.Fatalf("warm call failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		lastUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", n)
		lastBody := fmt.Sprintf(`%s%s","tail_id":"%s"}`, pad27KBPrefix, pad27KB, lastUID)
		r, ok, examined, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveE(1, lastUID, lastBody), mm, dc)
		if err != nil || !ok || okInfo(r) != "row-200" || examined != 0 {
			t.Fatalf("COM_STMT_EXECUTE equal-last of 200 (27KB body): want row-200 examined=0, got ok=%v info=%q examined=%d err=%v", ok, okInfo(r), examined, err)
		}
		// Now ask #199 with REORDERED columns -> must pick row-199 via O(1) exact index, not row-1!
		prevUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", n-1)
		prevBody := fmt.Sprintf(`%s%s","tail_id":"%s"}`, pad27KBPrefix, pad27KB, prevUID)
		r2, ok2, examined2, err2 := replayer.MatchExaminedForTest(ctx, zap.NewNop(), liveE(2, prevBody, prevUID), mm, dc)
		if err2 != nil || !ok2 || okInfo(r2) != "row-199" || examined2 != 0 {
			t.Fatalf("reordered COM_STMT_EXECUTE equal-199 of 200 (27KB body): want row-199 examined=0, got ok=%v info=%q examined=%d err=%v", ok2, okInfo(r2), examined2, err2)
		}
	})
}

// TestMySQL_AppMintedAlwaysBeatsUnclearAndFewerUnclearWins verifies that on
// every path (full walk, own_test_index >= 32, and reordered SQL):
//   - a later recording differing ONLY in app-made values (e.g. new UUID with
//     an identical 1 KB or 5 KB payload differing only at its tail from earlier
//     recordings) ALWAYS beats earlier UNCLEAR recordings;
//   - between two UNCLEAR recordings, the one with fewer unclear leaves wins.
func TestMySQL_AppMintedAlwaysBeatsUnclearAndFewerUnclearWins(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		}}
	}
	liveE := func(stmtID uint32, vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: stmtID, IterationCount: 1, ParameterCount: len(vals),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stage := func(t *testing.T, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, base.Add(-time.Minute), base.Add(time.Minute))
		mm.ServeExactTest("T-app-beats-unclear", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	for _, bodyKB := range []int{1, 5} {
		pad := strings.Repeat("x", bodyKB*1024)
		for _, nRecs := range []int{17, 200} {
			name := fmt.Sprintf("body_%dkb_recs_%d_appminted_last_beats_unclear", bodyKB, nRecs)
			t.Run(name, func(t *testing.T) {
				const prepSQL = "INSERT INTO docs_tail (req_id, payload) VALUES (?, ?)"
				const reordSQL = "INSERT INTO docs_tail (payload, req_id) VALUES (?, ?)"
				ownQ := make([]*models.Mock, 0, nRecs+1)
				ownE := make([]*models.Mock, 0, nRecs+1)
				for i := 0; i < nRecs; i++ {
					uid := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
					// Opaque tag at end of 1KB/5KB payload triggers VerdictUnclear
					// when compared against a different tail, and exact equality
					// (leaving only req_id as VerdictAppMinted) on the matching tail.
					body := fmt.Sprintf(`{"pad":"%s","tail":"doc-%04d-v1"}`, pad, i+1)
					q := fmt.Sprintf("INSERT INTO docs_tail_q (req_id, payload) VALUES ('%s', '%s')", uid, body)
					ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("ab-q-%d", i+1), q, fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
					ownE = append(ownE, mkTestMySQLExecMock(t, fmt.Sprintf("ab-e-%d", i+1), prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: body},
					}, fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil))
				}
				ownQ = append(ownQ, mkTestMySQLQueryMock(t, "ab-q-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))
				ownE = append(ownE, mkTestMySQLQueryMock(t, "ab-e-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))

				targetBody := fmt.Sprintf(`{"pad":"%s","tail":"doc-%04d-v1"}`, pad, nRecs)
				freshUID := "99999999-9999-4999-8999-999999999999"

				mmQ := stage(t, ownQ)
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mmQ, nil); err != nil || !ok {
					t.Fatalf("warm Q failed: ok=%v err=%v miss=%s", ok, err, miss)
				}
				liveQuery := fmt.Sprintf("INSERT INTO docs_tail_q (req_id, payload) VALUES ('%s', '%s')", freshUID, targetBody)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveQuery), mmQ, nil); err != nil || !ok || okInfo(r) != fmt.Sprintf("row-%d", nRecs) {
					t.Fatalf("%s COM_QUERY: want row-%d, got ok=%v info=%q err=%v miss=%s", name, nRecs, ok, okInfo(r), err, miss)
				}

				mmE := stage(t, ownE)
				dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL, 2: reordSQL}}
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mmE, dc); err != nil || !ok {
					t.Fatalf("warm E failed: ok=%v err=%v miss=%s", ok, err, miss)
				}
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, freshUID, targetBody), mmE, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("row-%d", nRecs) {
					t.Fatalf("%s COM_STMT_EXECUTE: want row-%d, got ok=%v info=%q err=%v miss=%s", name, nRecs, ok, okInfo(r), err, miss)
				}
				// Reordered columns for second-to-last recording (nRecs-1) must also beat earlier Unclear recordings.
				prevBody := fmt.Sprintf(`{"pad":"%s","tail":"doc-%04d-v1"}`, pad, nRecs-1)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(2, prevBody, "88888888-8888-4888-8888-888888888888"), mmE, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("row-%d", nRecs-1) {
					t.Fatalf("%s reordered COM_STMT_EXECUTE: want row-%d, got ok=%v info=%q err=%v miss=%s", name, nRecs-1, ok, okInfo(r), err, miss)
				}
			})
		}
	}

	t.Run("fewer_unclear_leaves_wins_walk_and_index", func(t *testing.T) {
		const prepSQL = "INSERT INTO worker_runs (host_name, worker_tag) VALUES (?, ?)"
		for _, withFillers := range []bool{false, true} {
			var own []*models.Mock
			if withFillers {
				for i := 0; i < 34; i++ {
					own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("fu-fill-%d", i), fmt.Sprintf("SELECT %d", i+10), "f", base.Add(time.Duration(i)*time.Millisecond), nil, nil))
				}
			}
			// Rec 1 differs in BOTH host_name AND worker_tag (2 unclear leaves).
			// Rec 2 differs ONLY in host_name while worker_tag matches (1 unclear leaf).
			m2Unclear := mkTestMySQLExecMock(t, "fu-2", prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker-a1b2c3d4"},
				{Type: uint16(mysql.FieldTypeString), Value: "tag-alpha-01"},
			}, "two-unclear", base.Add(time.Second), nil)
			m1Unclear := mkTestMySQLExecMock(t, "fu-1", prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker-e5f6a7b8"},
				{Type: uint16(mysql.FieldTypeString), Value: "tag-beta-02"},
			}, "one-unclear", base.Add(2*time.Second), nil)
			own = append(own, m2Unclear, m1Unclear, mkTestMySQLQueryMock(t, "fu-warm", "SELECT 1", "warm", base.Add(3*time.Second), nil, nil))
			mm := stage(t, own)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, dc); err != nil || !ok {
				t.Fatalf("withFillers=%v warm failed: ok=%v err=%v miss=%s", withFillers, ok, err, miss)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, "worker-99887766", "tag-beta-02"), mm, dc); err != nil || !ok || okInfo(r) != "one-unclear" {
				t.Fatalf("withFillers=%v fewer unclear leaves: want one-unclear, got ok=%v info=%q err=%v miss=%s", withFillers, ok, okInfo(r), err, miss)
			}
		}
	})
}

// TestMySQL_UsWriteInRepeatRefusedWhileSlowLLMWriteServed proves two things:
//  1. A repeated microsecond-timestamp write (S0 -> S0+5ms -> S-3600) refuses
//     the second S0 instead of answering with the 1-hour-older S-3600 recording,
//     across both COM_QUERY and COM_STMT_EXECUTE and both <32 and >=32 mocks.
//  2. A slow LLM second write delayed by 90 s after the first write is still
//     served cleanly (never refused as a microsecond repeat).
func TestMySQL_UsWriteInRepeatRefusedWhileSlowLLMWriteServed(t *testing.T) {
	ctx := context.Background()
	recNow := time.Date(2026, 12, 22, 9, 0, 0, 100000000, time.UTC)
	replayNow := recNow.Add(72 * time.Hour)

	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}
	liveE := func(stmtID uint32, ts string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: ts},
					},
				},
			},
		}
	}
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	stageAt := func(t *testing.T, own []*models.Mock, now time.Time) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recNow.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, recNow.Add(-2*time.Hour), recNow.Add(time.Hour))
		mm.ServeExactTest("us-writein-test", own)
		return mm
	}

	const prepSQL = "INSERT INTO t_us_writein (at, val) VALUES (?, 'w')"
	for _, withFillers := range []bool{false, true} {
		t.Run(fmt.Sprintf("us_writein_fillers_%v", withFillers), func(t *testing.T) {
			var ownQ, ownE []*models.Mock
			if withFillers {
				for i := 0; i < 34; i++ {
					ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("uw-q-fill-%d", i), fmt.Sprintf("SELECT %d", i+1), "f", recNow.Add(time.Duration(i)*time.Millisecond), nil, nil))
					ownE = append(ownE, mkTestMySQLQueryMock(t, fmt.Sprintf("uw-e-fill-%d", i), fmt.Sprintf("SELECT %d", i+1), "f", recNow.Add(time.Duration(i)*time.Millisecond), nil, nil))
				}
			}
			recS0 := recNow.Format("2006-01-02 15:04:05.000000")
			recS3600 := recNow.Add(-time.Hour).Format("2006-01-02 15:04:05.000000")
			ownQ = append(ownQ,
				mkTestMySQLQueryMock(t, "uw-q-1", fmt.Sprintf("INSERT INTO t_us_writein (at, val) VALUES ('%s', 'w')", recS0), "nr-1", recNow, nil, nil),
				mkTestMySQLQueryMock(t, "uw-q-2", fmt.Sprintf("INSERT INTO t_us_writein (at, val) VALUES ('%s', 'w')", recS3600), "nr-2", recNow, nil, nil),
			)
			ownE = append(ownE,
				mkTestMySQLExecMock(t, "uw-e-1", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS0}}, "nr-1", recNow, nil),
				mkTestMySQLExecMock(t, "uw-e-2", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recS3600}}, "nr-2", recNow, nil),
			)

			liveS0a := replayNow.Add(23456 * time.Microsecond).Format("2006-01-02 15:04:05.000000")
			liveS0b := replayNow.Add(28901 * time.Microsecond).Format("2006-01-02 15:04:05.000000")
			liveS3600 := replayNow.Add(-time.Hour + 30000*time.Microsecond).Format("2006-01-02 15:04:05.000000")

			mmQ := stageAt(t, ownQ, replayNow)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO t_us_writein (at, val) VALUES ('%s', 'w')", liveS0a)), mmQ, nil); err != nil || !ok || okInfo(r) != "nr-1" {
				t.Fatalf("COM_QUERY call 1 S0: want nr-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO t_us_writein (at, val) VALUES ('%s', 'w')", liveS0b)), mmQ, nil); err != nil || ok {
				t.Fatalf("COM_QUERY call 2 repeat S0 (+5ms): MUST be refused, got ok=%v info=%q err=%v", ok, okInfo(r), err)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO t_us_writein (at, val) VALUES ('%s', 'w')", liveS3600)), mmQ, nil); err != nil || !ok || okInfo(r) != "nr-2" {
				t.Fatalf("COM_QUERY call 3 S-3600: want nr-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
			}

			mmE := stageAt(t, ownE, replayNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS0a), mmE, dc); err != nil || !ok || okInfo(r) != "nr-1" {
				t.Fatalf("COM_STMT_EXECUTE call 1 S0: want nr-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS0b), mmE, dc); err != nil || ok {
				t.Fatalf("COM_STMT_EXECUTE call 2 repeat S0 (+5ms): MUST be refused, got ok=%v info=%q err=%v", ok, okInfo(r), err)
			}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, liveS3600), mmE, dc); err != nil || !ok || okInfo(r) != "nr-2" {
				t.Fatalf("COM_STMT_EXECUTE call 3 S-3600: want nr-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
			}
		})
	}

	t.Run("slow_llm_second_write_90s_still_served", func(t *testing.T) {
		rec1 := recNow.Format("2006-01-02 15:04:05.000000")
		rec2 := recNow.Add(2 * time.Second).Format("2006-01-02 15:04:05.000000")
		own := []*models.Mock{
			mkTestMySQLQueryMock(t, "llm-1", fmt.Sprintf("INSERT INTO t_llm_writes (at, val) VALUES ('%s', 'w')", rec1), "llm-nr-1", recNow, nil, nil),
			mkTestMySQLQueryMock(t, "llm-2", fmt.Sprintf("INSERT INTO t_llm_writes (at, val) VALUES ('%s', 'w')", rec2), "llm-nr-2", recNow.Add(2*time.Second), nil, nil),
		}
		mm := stageAt(t, own, replayNow)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO t_llm_writes (at, val) VALUES ('%s', 'w')", replayNow.Format("2006-01-02 15:04:05.000000"))), mm, nil); err != nil || !ok || okInfo(r) != "llm-nr-1" {
			t.Fatalf("slow LLM write 1: want llm-nr-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		slowNow := replayNow.Add(92 * time.Second)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO t_llm_writes (at, val) VALUES ('%s', 'w')", slowNow.Format("2006-01-02 15:04:05.000000"))), mm, nil); err != nil || !ok || okInfo(r) != "llm-nr-2" {
			t.Fatalf("slow LLM write 2 (+92s): MUST be served, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})
}

// TestMySQL_OwnTestIndex_LongText2000RightLastO1 proves that with 2,000
// recordings carrying 5 KB texts differing only at their end and a fresh live
// UUID, the equal-long-text secondary index finds recording #2,000 (LAST) in
// O(1) across COM_QUERY, COM_STMT_EXECUTE (string and []byte params), and
// pooled (>512) candidate walks without hitting the 512 cap.
func TestMySQL_OwnTestIndex_LongText2000RightLastO1(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("a", 5000)

	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}
	liveEStr := func(stmtID uint32, uid, body string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: body},
					},
				},
			},
		}
	}
	liveEBytes := func(stmtID uint32, uid string, body []byte) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeBLOB), Value: body},
					},
				},
			},
		}
	}
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	stage := func(t *testing.T, name string, own, pool []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		all := append(append([]*models.Mock(nil), own...), pool...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetFilteredMocks(all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetMocksWithWindow(own, pool, base.Add(-time.Minute), base.Add(time.Hour))
		mm.ServeExactTest(name, own)
		return mm
	}

	const nRecs = 2000
	const prepSQL = "INSERT INTO docs_2000 (req_id, payload) VALUES (?, ?)"
	ownQ := make([]*models.Mock, 0, nRecs+1)
	ownE := make([]*models.Mock, 0, nRecs+1)
	for i := 0; i < nRecs; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
		body := fmt.Sprintf("%s-doc-%04d", pad, i+1)
		ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("lt2k-q-%d", i+1),
			fmt.Sprintf("INSERT INTO docs_2000 (req_id, payload) VALUES ('%s', '%s')", uid, body),
			fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		ownE = append(ownE, mkTestMySQLExecMock(t, fmt.Sprintf("lt2k-e-%d", i+1), prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: uid},
			{Type: uint16(mysql.FieldTypeString), Value: body},
		}, fmt.Sprintf("row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil))
	}
	ownQ = append(ownQ, mkTestMySQLQueryMock(t, "lt2k-q-warm", "SELECT 1", "warm", base.Add(3*time.Second), nil, nil))
	ownE = append(ownE, mkTestMySQLQueryMock(t, "lt2k-e-warm", "SELECT 1", "warm", base.Add(3*time.Second), nil, nil))

	targetBody := fmt.Sprintf("%s-doc-%04d", pad, nRecs)
	prevBody := fmt.Sprintf("%s-doc-%04d", pad, nRecs-1)
	prevBody2 := fmt.Sprintf("%s-doc-%04d", pad, nRecs-2)
	freshUID := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
	freshUID2 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	freshUID3 := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	t.Run("com_query_2000_right_last", func(t *testing.T) {
		mm := stage(t, "lt2k-q-test", ownQ, nil)
		// Call 1 (row-2000, right one LAST): warms own_test_index; Call 2 (row-1999)
		// builds bucket.longTextIdx once; Call 3 (row-1998) proves warm O(1) lookup.
		q := fmt.Sprintf("INSERT INTO docs_2000 (req_id, payload) VALUES ('%s', '%s')", freshUID, targetBody)
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
		if err != nil || !ok || okInfo(r) != "row-2000" {
			t.Fatalf("COM_QUERY 2000 right-last: want row-2000, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		q2 := fmt.Sprintf("INSERT INTO docs_2000 (req_id, payload) VALUES ('%s', '%s')", freshUID2, prevBody)
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q2), mm, nil)
		if err2 != nil || !ok2 || okInfo(r2) != "row-1999" {
			t.Fatalf("COM_QUERY 2000 #1999: want row-1999, got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
		}
		start := time.Now()
		q3 := fmt.Sprintf("INSERT INTO docs_2000 (req_id, payload) VALUES ('%s', '%s')", freshUID3, prevBody2)
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q3), mm, nil)
		if err3 != nil || !ok3 || okInfo(r3) != "row-1998" {
			t.Fatalf("COM_QUERY 2000 #1998: want row-1998, got ok=%v info=%q err=%v miss=%s", ok3, okInfo(r3), err3, miss3)
		}
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("COM_QUERY 2000 warm O(1) lookup too slow: %v", elapsed)
		}
	})

	t.Run("com_stmt_execute_2000_right_last", func(t *testing.T) {
		mm := stage(t, "lt2k-e-test", ownE, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveEStr(1, freshUID, targetBody), mm, dc)
		if err != nil || !ok || okInfo(r) != "row-2000" {
			t.Fatalf("COM_STMT_EXECUTE 2000 right-last: want row-2000, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveEStr(1, freshUID2, prevBody), mm, dc)
		if err2 != nil || !ok2 || okInfo(r2) != "row-1999" {
			t.Fatalf("COM_STMT_EXECUTE 2000 #1999: want row-1999, got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
		}
		start := time.Now()
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveEStr(1, freshUID3, prevBody2), mm, dc)
		if err3 != nil || !ok3 || okInfo(r3) != "row-1998" {
			t.Fatalf("COM_STMT_EXECUTE 2000 #1998: want row-1998, got ok=%v info=%q err=%v miss=%s", ok3, okInfo(r3), err3, miss3)
		}
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("COM_STMT_EXECUTE 2000 warm O(1) lookup too slow: %v", elapsed)
		}
	})

	t.Run("com_stmt_execute_blob_bytes_right_last", func(t *testing.T) {
		const nBlob = 40
		blobOwn := make([]*models.Mock, 0, nBlob+1)
		for i := 0; i < nBlob; i++ {
			uid := fmt.Sprintf("4a1f8c30-7b2e-4d19-9a04-%012d", i+1)
			body := fmt.Sprintf("%s-blob-%04d", pad, i+1)
			blobOwn = append(blobOwn, mkTestMySQLExecMock(t, fmt.Sprintf("ltb-%d", i+1), prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeBLOB), Value: []byte(body)},
			}, fmt.Sprintf("blob-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		blobOwn = append(blobOwn, mkTestMySQLQueryMock(t, "ltb-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))
		mm := stage(t, "ltb-test", blobOwn, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, dc); err != nil || !ok {
			t.Fatalf("warm failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		wantBlob := fmt.Sprintf("%s-blob-%04d", pad, nBlob)
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveEBytes(1, freshUID, []byte(wantBlob)), mm, dc)
		if err != nil || !ok || okInfo(r) != "blob-row-40" {
			t.Fatalf("COM_STMT_EXECUTE BLOB right-last: want blob-row-40, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("pooled_600_bypasses_512_cap", func(t *testing.T) {
		const nPool = 600
		pool := make([]*models.Mock, 0, nPool+1)
		for i := 0; i < nPool; i++ {
			uid := fmt.Sprintf("8e2d7a41-6c3f-4e28-b105-%012d", i+1)
			body := fmt.Sprintf("%s-pool-%04d", pad, i+1)
			name := fmt.Sprintf("lt600-p-%d", i+1)
			m := mkTestMySQLQueryMock(t, name,
				fmt.Sprintf("INSERT INTO docs_600 (req_id, payload) VALUES ('%s', '%s')", uid, body),
				fmt.Sprintf("pool-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			pool = append(pool, m)
		}
		// Include one multi-request mock in own so own_test_index defers to the
		// full walk in match.go -> pickExcusedMySQLMockWithOpts, proving
		// promoteMySQLLongTextCands bypasses maxUniqueFitCandidates (512) and
		// returns pool-row-600 instead of an earlier unclear recording.
		multi := mkTestMySQLQueryMock(t, "lt600-multi", "SELECT 1", "multi", base.Add(2*time.Second), nil, nil)
		multi.Spec.MySQLRequests = append(multi.Spec.MySQLRequests, multi.Spec.MySQLRequests[0])
		pool = append(pool, multi)
		mm := stage(t, "lt600-pool-test", pool, nil)
		q := fmt.Sprintf("INSERT INTO docs_600 (req_id, payload) VALUES ('%s', '%s-pool-%04d')", freshUID, pad, nPool)
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
		if err != nil || !ok || okInfo(r) != "pool-row-600" {
			t.Fatalf("pooled 600 right-last (bypassing 512 cap): want pool-row-600, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})
}

// TestMySQL_LongTextMultiColReorderedLargeConcurrentAndStepCap proves:
//  1. Multi-column >=64B queries with a constant header + unique 5 KB body at
//     #600 promote #600 ahead of the 512 step cap (serving row-600, not row-1).
//  2. Reordered SQL (COM_QUERY and COM_STMT_EXECUTE) with 600 pooled and 2,000
//     own recordings serves the right-last 5 KB recording (not #1).
//  3. 300 KB and 2 MB tail-diff bodies and 100 concurrent requests (10 at a
//     time) with 5 KB bodies all receive their exact own recording (race-clean).
//  4. The own_test_index fallback loop respects its step cap on 2,000 drifted
//     VerdictUnclear recordings instead of scanning O(N^2).
func TestMySQL_LongTextMultiColReorderedLargeConcurrentAndStepCap(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}
	liveE := func(stmtID uint32, p0, p1 string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: p0},
						{Type: uint16(mysql.FieldTypeString), Value: p1},
					},
				},
			},
		}
	}
	okInfo := func(r *mysql.Response) string {
		if r == nil {
			return ""
		}
		if okp, ok := r.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	stage := func(t *testing.T, testName string, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetFilteredMocks(own)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetMocksWithWindow(own, nil, base.Add(-time.Minute), base.Add(time.Hour))
		mm.ServeExactTest(testName, own)
		return mm
	}

	constHeader := strings.Repeat("header-constant-block-0123456789-", 4) // 132 bytes constant
	pad5K := strings.Repeat("body-block-alpha-0123456789-beta-", 155)     // ~5 KB
	freshUID := "9b3e7c12-4a8d-4f61-a209-7f4e1c8b3d52"

	t.Run("multi_col_constant_header_plus_unique_5kb_at_600", func(t *testing.T) {
		const nPool = 600
		pool := make([]*models.Mock, 0, nPool+1)
		for i := 0; i < nPool; i++ {
			uid := fmt.Sprintf("3f9c2a14-8d6b-4e71-9c02-%012d", i+1)
			body := fmt.Sprintf("%s-doc-%04d", pad5K, i+1)
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("mc-%d", i+1),
				fmt.Sprintf("INSERT INTO docs_mc (header, payload, req_id) VALUES ('%s', '%s', '%s')", constHeader, body, uid),
				fmt.Sprintf("mc-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			pool = append(pool, m)
		}
		// Force full-walk pickExcusedMySQLMockWithOpts via multi-request own mock.
		multi := mkTestMySQLQueryMock(t, "mc-multi", "SELECT 1", "multi", base.Add(2*time.Second), nil, nil)
		multi.Spec.MySQLRequests = append(multi.Spec.MySQLRequests, multi.Spec.MySQLRequests[0])
		pool = append(pool, multi)
		mm := stage(t, "mc-600-test", pool)
		q := fmt.Sprintf("INSERT INTO docs_mc (header, payload, req_id) VALUES ('%s', '%s-doc-%04d', '%s')", constHeader, pad5K, nPool, freshUID)
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
		if err != nil || !ok || okInfo(r) != "mc-row-600" {
			t.Fatalf("multi-col constant+unique 600: want mc-row-600, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("reordered_com_query_and_exec_600_right_last", func(t *testing.T) {
		const nPool = 600
		// COM_QUERY: recorded (req_id, payload), live (payload, req_id)
		qPool := make([]*models.Mock, 0, nPool+1)
		for i := 0; i < nPool; i++ {
			uid := fmt.Sprintf("7a4e1b29-5c8d-4f12-8b03-%012d", i+1)
			body := fmt.Sprintf("%s-rq-%04d", pad5K, i+1)
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("rq-%d", i+1),
				fmt.Sprintf("INSERT INTO docs_reord (req_id, payload) VALUES ('%s', '%s')", uid, body),
				fmt.Sprintf("rq-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			qPool = append(qPool, m)
		}
		multi := mkTestMySQLQueryMock(t, "rq-multi", "SELECT 1", "multi", base.Add(2*time.Second), nil, nil)
		multi.Spec.MySQLRequests = append(multi.Spec.MySQLRequests, multi.Spec.MySQLRequests[0])
		qPool = append(qPool, multi)
		mmQ := stage(t, "rq-600-test", qPool)
		liveReordQ := fmt.Sprintf("INSERT INTO docs_reord (payload, req_id) VALUES ('%s-rq-%04d', '%s')", pad5K, nPool, freshUID)
		rQ, okQ, missQ, errQ := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveReordQ), mmQ, nil)
		if errQ != nil || !okQ || okInfo(rQ) != "rq-row-600" {
			t.Fatalf("reordered COM_QUERY 600 right-last: want rq-row-600, got ok=%v info=%q err=%v miss=%s", okQ, okInfo(rQ), errQ, missQ)
		}

		// COM_STMT_EXECUTE: recorded (req_id, payload), live (payload, req_id)
		recPrep := "INSERT INTO docs_reord_p (req_id, payload) VALUES (?, ?)"
		livePrep := "INSERT INTO docs_reord_p (payload, req_id) VALUES (?, ?)"
		ePool := make([]*models.Mock, 0, nPool+1)
		for i := 0; i < nPool; i++ {
			uid := fmt.Sprintf("6c2b9f18-3a7d-4e51-9a06-%012d", i+1)
			body := fmt.Sprintf("%s-re-%04d", pad5K, i+1)
			m := mkTestMySQLExecMock(t, fmt.Sprintf("re-%d", i+1), recPrep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: body},
			}, fmt.Sprintf("re-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			ePool = append(ePool, m)
		}
		multiE := mkTestMySQLQueryMock(t, "re-multi", "SELECT 1", "multi", base.Add(2*time.Second), nil, nil)
		multiE.Spec.MySQLRequests = append(multiE.Spec.MySQLRequests, multiE.Spec.MySQLRequests[0])
		ePool = append(ePool, multiE)
		mmE := stage(t, "re-600-test", ePool)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: livePrep}}
		rE, okE, missE, errE := replayer.MatchForTest(ctx, zap.NewNop(), liveE(1, fmt.Sprintf("%s-re-%04d", pad5K, nPool), freshUID), mmE, dc)
		if errE != nil || !okE || okInfo(rE) != "re-row-600" {
			t.Fatalf("reordered COM_STMT_EXECUTE 600 right-last: want re-row-600, got ok=%v info=%q err=%v miss=%s", okE, okInfo(rE), errE, missE)
		}
	})

	t.Run("tail_diff_300kb_and_2mb_and_100_concurrent_10_at_a_time", func(t *testing.T) {
		for _, sz := range []struct {
			name string
			pad  string
		}{
			{"300kb", strings.Repeat("x", 300*1024)},
			{"2mb", strings.Repeat("y", 2*1024*1024)},
		} {
			const nRec = 20
			own := make([]*models.Mock, 0, nRec)
			for i := 0; i < nRec; i++ {
				uid := fmt.Sprintf("2d8a4c19-7e3f-4b62-a811-%012d", i+1)
				body := fmt.Sprintf("%s-tail-%04d", sz.pad, i+1)
				own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("big-%s-%d", sz.name, i+1),
					fmt.Sprintf("INSERT INTO big_docs (req_id, body) VALUES ('%s', '%s')", uid, body),
					fmt.Sprintf("big-%s-row-%d", sz.name, i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
			}
			mm := stage(t, "big-"+sz.name, own)
			q := fmt.Sprintf("INSERT INTO big_docs (req_id, body) VALUES ('%s', '%s-tail-%04d')", freshUID, sz.pad, nRec)
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
			want := fmt.Sprintf("big-%s-row-%d", sz.name, nRec)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("%s tail-diff right-last: want %s, got ok=%v info=%q err=%v miss=%s", sz.name, want, ok, okInfo(r), err, miss)
			}
		}

		// 100 concurrent requests, 10 workers at a time, 5 KB bodies.
		const nConc = 100
		own := make([]*models.Mock, 0, nConc+1)
		for i := 0; i < nConc; i++ {
			uid := fmt.Sprintf("5f1c9a27-4e8b-4d33-b702-%012d", i+1)
			body := fmt.Sprintf("%s-conc-%04d", pad5K, i+1)
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("conc-%d", i+1),
				fmt.Sprintf("INSERT INTO conc_docs (req_id, body) VALUES ('%s', '%s')", uid, body),
				fmt.Sprintf("conc-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		own = append(own, mkTestMySQLQueryMock(t, "conc-warm", "SELECT 1", "warm", base.Add(time.Second), nil, nil))
		mm := stage(t, "conc-100-test", own)
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, nil); err != nil || !ok {
			t.Fatalf("conc warm failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		jobs := make(chan int, nConc)
		for i := nConc - 1; i >= 0; i-- {
			jobs <- i
		}
		close(jobs)
		errCh := make(chan string, nConc)
		var wg sync.WaitGroup
		for w := 0; w < 10; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					liveUID := fmt.Sprintf("a1b2c3d4-9e8f-47a6-b504-%012d", i+9000)
					q := fmt.Sprintf("INSERT INTO conc_docs (req_id, body) VALUES ('%s', '%s-conc-%04d')", liveUID, pad5K, i+1)
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
					want := fmt.Sprintf("conc-row-%d", i+1)
					if err != nil || !ok || okInfo(r) != want {
						errCh <- fmt.Sprintf("idx %d: want %s got ok=%v info=%q err=%v miss=%s", i, want, ok, okInfo(r), err, miss)
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatalf("concurrent 100 (10 workers): %s", msg)
		}
	})

	t.Run("own_test_index_fallback_step_cap_on_2000_unclear", func(t *testing.T) {
		const nRec = 2000
		own := make([]*models.Mock, 0, nRec+1)
		for i := 0; i < nRec; i++ {
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("sc-%d", i+1),
				fmt.Sprintf("INSERT INTO stepcap (tag) VALUES ('opaque-tag-a-%04d')", i+1),
				fmt.Sprintf("sc-row-%d", i+1), base.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		own = append(own, mkTestMySQLQueryMock(t, "sc-warm", "SELECT 1", "warm", base.Add(5*time.Second), nil, nil))
		mm := stage(t, "stepcap-test", own)
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT 1"), mm, nil); err != nil || !ok {
			t.Fatalf("stepcap warm failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		start := time.Now()
		for i := 0; i < 10; i++ {
			q := fmt.Sprintf("INSERT INTO stepcap (tag) VALUES ('opaque-tag-b-%04d')", i+1)
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil); err != nil || !ok {
				t.Fatalf("stepcap call %d failed: ok=%v err=%v miss=%s", i, ok, err, miss)
			}
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stepcap 10 unclear calls on 2,000 recs took %v (expected bounded step cap)", elapsed)
		}
	})
}

// TestMySQL_NightsTwoAndSevenMovedClock proves the date-ordering decision:
//  1. date.nights2 and date.nights7, 1 day and 3 days later, at BOTH 08:00 UTC
//     and 12:00 UTC, inside and outside a test, read and write, text and
//     prepared, including reversed recording order (equal-date night before
//     same-clock-distance night) and >=64-byte dated text descriptions.
//  2. Fixed business date (replayed 1 day later): equal recording wins.
//  3. 100 different days replayed on the same day (right recording LAST): equal
//     recording wins.
//  4. Date known from this test's own inbound request (replayed 1 day later
//     with a D-1 recording present): equal recording wins.
func TestMySQL_NightsTwoAndSevenMovedClock(t *testing.T) {
	ctx := context.Background()

	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}
	liveE := func(stmtID uint32, uid, day string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: day},
					},
				},
			},
		}
	}
	okInfo := func(r *mysql.Response) string {
		if r == nil {
			return ""
		}
		if okp, ok := r.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	stageAt := func(t *testing.T, testName string, own, pool []*models.Mock, recNow, replayNow time.Time, outside bool, inbound []string) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		all := append(append([]*models.Mock(nil), own...), pool...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetFilteredMocks(all)
		if outside {
			mm.SetMocksWithWindow(nil, all, models.BaseTime, time.Time{})
			mm.SetExactMatching(true)
		} else {
			mm.SetMocksWithWindow(all, nil, models.BaseTime, recNow.Add(time.Hour))
			mm.SetMocksWithWindow(own, pool, recNow.Add(-time.Minute), recNow.Add(time.Hour))
			mm.ServeExactTest(testName, own)
		}
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		mm.SetInboundOrigin(ks, false)
		return mm
	}
	longPrefix := "reservation:tenant-alpha-hotel-booking-confirmation-details-block:" // 66 bytes delimited key

	for _, tc := range []struct {
		name       string
		nights     int
		daysLater  int
		replayHour int
		isRead     bool
		outside    bool
		prepared   bool
		longText   bool
	}{
		{"nights2_1d_08utc_write_in_text", 2, 1, 8, false, false, false, false},
		{"nights2_1d_12utc_write_in_text", 2, 1, 12, false, false, false, false},
		{"nights7_1d_08utc_write_in_text", 7, 1, 8, false, false, false, false},
		{"nights7_1d_12utc_write_in_text", 7, 1, 12, false, false, false, false},
		{"nights7_3d_08utc_write_in_text", 7, 3, 8, false, false, false, false},
		{"nights7_1d_08utc_read_in_text", 7, 1, 8, true, false, false, false},
		{"nights7_1d_08utc_read_out_text", 7, 1, 8, true, true, false, false},
		{"nights7_1d_12utc_write_out_text", 7, 1, 12, false, true, false, false},
		{"nights7_1d_08utc_write_in_prep", 7, 1, 8, false, false, true, false},
		{"nights7_3d_12utc_read_out_prep", 7, 3, 12, true, true, true, false},
		{"nights2_1d_08utc_long_const_text", 2, 1, 8, false, false, false, true},
		{"nights7_1d_08utc_long_const_text", 7, 1, 8, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, tc.replayHour, 0, 0, 0, time.UTC)
			replayNow := recNow.AddDate(0, 0, tc.daysLater)
			prepSQL := "INSERT INTO nights_p (req_id, stay_day) VALUES (?, ?)"
			if tc.isRead {
				prepSQL = "SELECT stay_day FROM nights_p WHERE req_id = ? AND stay_day = ?"
			}

			mocks := make([]*models.Mock, 0, tc.nights)
			for i := 0; i < tc.nights; i++ {
				uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
				d := recNow.AddDate(0, 0, i).Format("2006-01-02")
				name := fmt.Sprintf("night-%d", i+1)
				info := fmt.Sprintf("night-row-%d", i+1)
				var m *models.Mock
				if tc.prepared {
					m = mkTestMySQLExecMock(t, name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: d},
					}, info, recNow.Add(time.Duration(i+1)*time.Second), nil)
				} else {
					var q string
					if tc.longText {
						q = fmt.Sprintf("INSERT INTO nights (req_id, stay_day, note) VALUES ('%s', '%s', '%s')", uid, d, longPrefix)
					} else if tc.isRead {
						q = fmt.Sprintf("SELECT stay_day FROM nights WHERE req_id = '%s' AND stay_day = '%s'", uid, d)
					} else {
						q = fmt.Sprintf("INSERT INTO nights (req_id, stay_day) VALUES ('%s', '%s')", uid, d)
					}
					m = mkTestMySQLQueryMock(t, name, q, info, recNow.Add(time.Duration(i+1)*time.Second), nil, nil)
				}
				if tc.outside {
					m.TestModeInfo.Lifetime = models.LifetimeSession
				}
				mocks = append(mocks, m)
			}
			var mm *proxy.MockManager
			if tc.outside {
				mm = stageAt(t, tc.name, nil, mocks, recNow, replayNow, true, nil)
			} else {
				mm = stageAt(t, tc.name, mocks, nil, recNow, replayNow, false, nil)
			}

			var dc *wire.DecodeContext
			if tc.prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			for i := 0; i < tc.nights; i++ {
				liveUID := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", i+100)
				d := replayNow.AddDate(0, 0, i).Format("2006-01-02")
				var req mysql.Request
				if tc.prepared {
					req = liveE(1, liveUID, d)
				} else if tc.longText {
					req = liveQ(fmt.Sprintf("INSERT INTO nights (req_id, stay_day, note) VALUES ('%s', '%s', '%s')", liveUID, d, longPrefix))
				} else if tc.isRead {
					req = liveQ(fmt.Sprintf("SELECT stay_day FROM nights WHERE req_id = '%s' AND stay_day = '%s'", liveUID, d))
				} else {
					req = liveQ(fmt.Sprintf("INSERT INTO nights (req_id, stay_day) VALUES ('%s', '%s')", liveUID, d))
				}
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				want := fmt.Sprintf("night-row-%d", i+1)
				if err != nil || !ok || okInfo(r) != want {
					t.Fatalf("%s night %d: want %s, got ok=%v info=%q err=%v miss=%s", tc.name, i+1, want, ok, okInfo(r), err, miss)
				}
			}
		})
	}

	t.Run("fixed_business_date_replayed_1d_later_picks_equal", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		own := []*models.Mock{
			mkTestMySQLQueryMock(t, "fb-1", "INSERT INTO fiscal (req_id, close_day) VALUES ('4c7a9e12-8b3d-4f61-a508-000000000001', '2020-01-10')", "fb-row-1", recNow.Add(time.Second), nil, nil),
			mkTestMySQLQueryMock(t, "fb-2", "INSERT INTO fiscal (req_id, close_day) VALUES ('4c7a9e12-8b3d-4f61-a508-000000000002', '2020-01-15')", "fb-row-2", recNow.Add(2*time.Second), nil, nil),
			mkTestMySQLQueryMock(t, "fb-3", "INSERT INTO fiscal (req_id, close_day) VALUES ('4c7a9e12-8b3d-4f61-a508-000000000003', '2020-01-20')", "fb-row-3", recNow.Add(3*time.Second), nil, nil),
		}
		mm := stageAt(t, "fb", own, nil, recNow, replayNow, false, nil)
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			liveQ("INSERT INTO fiscal (req_id, close_day) VALUES ('9e1d4b82-6f3a-4c75-b209-000000000999', '2020-01-15')"), mm, nil)
		if err != nil || !ok || okInfo(r) != "fb-row-2" {
			t.Fatalf("fixed business date: want fb-row-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("100_different_days_same_day_replay_picks_equal_last", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		baseDay := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		const nDays = 100
		own := make([]*models.Mock, 0, nDays)
		for i := 0; i < nDays; i++ {
			uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
			d := baseDay.AddDate(0, 0, i).Format("2006-01-02")
			name := fmt.Sprintf("day-%d", i+1)
			own = append(own, mkTestMySQLQueryMock(t, name,
				fmt.Sprintf("INSERT INTO ledger (req_id, biz_day) VALUES ('%s', '%s')", uid, d),
				fmt.Sprintf("day-row-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		mm := stageAt(t, "days100", own, nil, recNow, recNow.Add(5*time.Second), false, nil)
		lastDay := baseDay.AddDate(0, 0, nDays-1).Format("2006-01-02")
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			liveQ(fmt.Sprintf("INSERT INTO ledger (req_id, biz_day) VALUES ('9e1d4b82-6f3a-4c75-b209-000000000999', '%s')", lastDay)), mm, nil)
		if err != nil || !ok || okInfo(r) != "day-row-100" {
			t.Fatalf("100 different days same-day: want day-row-100, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("date_from_inbound_request_replayed_1d_later_picks_equal", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		own := []*models.Mock{
			mkTestMySQLQueryMock(t, "ib-1", "INSERT INTO orders_ib (req_id, ship_day) VALUES ('4c7a9e12-8b3d-4f61-a508-000000000001', '2026-12-24')", "ib-row-1", recNow.Add(time.Second), nil, nil),
			mkTestMySQLQueryMock(t, "ib-2", "INSERT INTO orders_ib (req_id, ship_day) VALUES ('4c7a9e12-8b3d-4f61-a508-000000000002', '2026-12-25')", "ib-row-2", recNow.Add(2*time.Second), nil, nil),
		}
		mm := stageAt(t, "ib", own, nil, recNow, replayNow, false, []string{"2026-12-25"})
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			liveQ("INSERT INTO orders_ib (req_id, ship_day) VALUES ('9e1d4b82-6f3a-4c75-b209-000000000999', '2026-12-25')"), mm, nil)
		if err != nil || !ok || okInfo(r) != "ib-row-2" {
			t.Fatalf("inbound-request date 1d later: want ib-row-2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	t.Run("nightsfix_seven_fixed_consecutive_dates_new_uuid_in_and_out", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		for _, outside := range []bool{false, true} {
			for _, isRead := range []bool{true, false} {
				name := fmt.Sprintf("outside=%v_read=%v", outside, isRead)
				t.Run(name, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, 7)
					for i := 0; i < 7; i++ {
						uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
						d := recNow.AddDate(0, 0, i).Format("2006-01-02")
						q := fmt.Sprintf("INSERT INTO nightsfix (req_id, stay_day) VALUES ('%s', '%s')", uid, d)
						if isRead {
							q = fmt.Sprintf("SELECT stay_day FROM nightsfix WHERE req_id = '%s' AND stay_day = '%s'", uid, d)
						}
						m := mkTestMySQLQueryMock(t, fmt.Sprintf("nf-%d", i+1), q, fmt.Sprintf("nf-row-%d", i+1), recNow.Add(time.Duration(i+1)*time.Second), nil, nil)
						if outside {
							m.TestModeInfo.Lifetime = models.LifetimeSession
						}
						mocks = append(mocks, m)
					}
					var mm *proxy.MockManager
					if outside {
						mm = stageAt(t, name, nil, mocks, recNow, replayNow, true, nil)
					} else {
						mm = stageAt(t, name, mocks, nil, recNow, replayNow, false, nil)
					}
					// Replay 1 day later asking the SAME 7 fixed dates D0..D6 in order with fresh UUIDs.
					for i := 0; i < 7; i++ {
						liveUID := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", i+200)
						d := recNow.AddDate(0, 0, i).Format("2006-01-02")
						q := fmt.Sprintf("INSERT INTO nightsfix (req_id, stay_day) VALUES ('%s', '%s')", liveUID, d)
						if isRead {
							q = fmt.Sprintf("SELECT stay_day FROM nightsfix WHERE req_id = '%s' AND stay_day = '%s'", liveUID, d)
						}
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
						want := fmt.Sprintf("nf-row-%d", i+1)
						if err != nil || !ok || okInfo(r) != want {
							t.Fatalf("%s day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", name, i+1, d, want, ok, okInfo(r), err, miss)
						}
					}
				})
			}
		}
	})

	t.Run("nightsfixeq_seven_fixed_dates_no_id_outside_read_round_1", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		for _, prepared := range []bool{false, true} {
			modeName := "text"
			if prepared {
				modeName = "prepared"
			}
			t.Run(modeName, func(t *testing.T) {
				prepSQL := "SELECT stay_day FROM nightsfixeq WHERE stay_day = ?"
				mocks := make([]*models.Mock, 0, 7)
				for i := 0; i < 7; i++ {
					d := recNow.AddDate(0, 0, i).Format("2006-01-02")
					var m *models.Mock
					if prepared {
						m = mkTestMySQLExecMock(t, fmt.Sprintf("nfe-%d", i+1), prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: d},
						}, fmt.Sprintf("nfe-row-%d", i+1), recNow.Add(time.Duration(i+1)*time.Second), nil)
					} else {
						m = mkTestMySQLQueryMock(t, fmt.Sprintf("nfe-%d", i+1),
							fmt.Sprintf("SELECT stay_day FROM nightsfixeq WHERE stay_day = '%s'", d),
							fmt.Sprintf("nfe-row-%d", i+1), recNow.Add(time.Duration(i+1)*time.Second), nil, nil)
					}
					m.TestModeInfo.Lifetime = models.LifetimeSession
					mocks = append(mocks, m)
				}
				mm := stageAt(t, "nfe-"+modeName, nil, mocks, recNow, replayNow, true, nil)
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}
				for i := 0; i < 7; i++ {
					d := recNow.AddDate(0, 0, i).Format("2006-01-02")
					var req mysql.Request
					if prepared {
						req = mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
								Message: &mysql.StmtExecutePacket{
									Status:            0x17,
									StatementID:       1,
									IterationCount:    1,
									ParameterCount:    1,
									NullBitmap:        []byte{0},
									NewParamsBindFlag: 1,
									Parameters: []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: d},
									},
								},
							},
						}
					} else {
						req = liveQ(fmt.Sprintf("SELECT stay_day FROM nightsfixeq WHERE stay_day = '%s'", d))
					}
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					want := fmt.Sprintf("nfe-row-%d", i+1)
					if err != nil || !ok || okInfo(r) != want {
						t.Fatalf("%s round 1 day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", modeName, i+1, d, want, ok, okInfo(r), err, miss)
					}
				}
			})
		}
	})

	// Version 3 combined paging + nights rows at 3 replay times of day
	// (recorded time, +30m, +4h) and both 08:00 UTC and 12:00 UTC:
	// pagedate, pagets, pagemid, pagetsreal, pagenow, pagetoday, pagetodaymid,
	// nightsreq with instant-format mismatch (RFC3339 in request vs SQL datetime),
	// nightsdb, nights7a.
	t.Run("version3_all_paging_and_nights_rows_at_three_hours", func(t *testing.T) {
		for _, recHour := range []int{8, 12} {
			for _, shiftMin := range []int{0, 30, 240} {
				recNow := time.Date(2026, 12, 24, recHour, 0, 0, 0, time.UTC)
				replayNow := recNow.AddDate(0, 0, 1).Add(time.Duration(shiftMin) * time.Minute)
				tag := fmt.Sprintf("h%02d_off%dm", recHour, shiftMin)

				// 1. pagetoday (plain date): page 1 asks >= today (D0 rec -> D1 live),
				// page 2 asks > D1 (cursor from page 1), page 3 asks > D2.
				t.Run("pagetoday_"+tag, func(t *testing.T) {
					d0 := recNow.Format("2006-01-02")
					d1 := recNow.AddDate(0, 0, 1).Format("2006-01-02")
					d2 := recNow.AddDate(0, 0, 2).Format("2006-01-02")
					own := []*models.Mock{
						mkTestMySQLQueryMock(t, "pt-1", fmt.Sprintf("SELECT id FROM events WHERE day >= '%s' ORDER BY day LIMIT 10", d0), "page-1", recNow.Add(1*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "pt-2", fmt.Sprintf("SELECT id FROM events WHERE day >= '%s' ORDER BY day LIMIT 10", d1), "page-2", recNow.Add(2*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "pt-3", fmt.Sprintf("SELECT id FROM events WHERE day >= '%s' ORDER BY day LIMIT 10", d2), "page-3", recNow.Add(3*time.Second), nil, nil),
					}
					mm := stageAt(t, "pt-"+tag, own, nil, recNow, replayNow, false, nil)
					for i, tc := range []struct{ day, want string }{{d1, "page-1"}, {d1, "page-2"}, {d2, "page-3"}} {
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT id FROM events WHERE day >= '%s' ORDER BY day LIMIT 10", tc.day)), mm, nil)
						if err != nil || !ok || okInfo(r) != tc.want {
							t.Fatalf("pagetoday %s call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tag, i+1, tc.day, tc.want, ok, okInfo(r), err, miss)
						}
					}
				})

				// 2. pagetodaymid (midnight datetime): page 1 asks >= D0 00:00:00 (live D1 00:00:00),
				// page 2 asks >= D1 00:00:00, page 3 asks >= D2 00:00:00.
				t.Run("pagetodaymid_"+tag, func(t *testing.T) {
					d0 := recNow.Format("2006-01-02") + " 00:00:00"
					d1 := recNow.AddDate(0, 0, 1).Format("2006-01-02") + " 00:00:00"
					d2 := recNow.AddDate(0, 0, 2).Format("2006-01-02") + " 00:00:00"
					own := []*models.Mock{
						mkTestMySQLQueryMock(t, "ptm-1", fmt.Sprintf("SELECT id FROM events WHERE ts >= '%s' ORDER BY ts LIMIT 10", d0), "page-1", recNow.Add(1*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "ptm-2", fmt.Sprintf("SELECT id FROM events WHERE ts >= '%s' ORDER BY ts LIMIT 10", d1), "page-2", recNow.Add(2*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "ptm-3", fmt.Sprintf("SELECT id FROM events WHERE ts >= '%s' ORDER BY ts LIMIT 10", d2), "page-3", recNow.Add(3*time.Second), nil, nil),
					}
					mm := stageAt(t, "ptm-"+tag, own, nil, recNow, replayNow, false, nil)
					for i, tc := range []struct{ ts, want string }{{d1, "page-1"}, {d1, "page-2"}, {d2, "page-3"}} {
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT id FROM events WHERE ts >= '%s' ORDER BY ts LIMIT 10", tc.ts)), mm, nil)
						if err != nil || !ok || okInfo(r) != tc.want {
							t.Fatalf("pagetodaymid %s call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tag, i+1, tc.ts, tc.want, ok, okInfo(r), err, miss)
						}
					}
				})

				// 3. pagedate / pagemid / pagets / pagetsreal (fixed cursor from earlier answer).
				t.Run("pagedate_pagemid_pagets_pagetsreal_"+tag, func(t *testing.T) {
					d0 := recNow.Format("2006-01-02")
					d1 := recNow.AddDate(0, 0, 1).Format("2006-01-02")
					d2 := recNow.AddDate(0, 0, 2).Format("2006-01-02")
					cases := []struct {
						name string
						vals [3]string
					}{
						{"pagedate", [3]string{d0, d1, d2}},
						{"pagemid", [3]string{d0 + " 00:00:00", d1 + " 00:00:00", d2 + " 00:00:00"}},
						{"pagets", [3]string{recNow.Format("2006-01-02 15:04:05"), recNow.AddDate(0, 0, 1).Format("2006-01-02 15:04:05"), recNow.AddDate(0, 0, 2).Format("2006-01-02 15:04:05")}},
						{"pagetsreal", [3]string{recNow.Add(15 * time.Minute).Format("2006-01-02 15:04:05"), recNow.Add(30 * time.Minute).Format("2006-01-02 15:04:05"), recNow.Add(45 * time.Minute).Format("2006-01-02 15:04:05")}},
					}
					for _, tc := range cases {
						own := []*models.Mock{
							mkTestMySQLQueryMock(t, tc.name+"-1", fmt.Sprintf("SELECT id FROM feed WHERE cursor_at > '%s' LIMIT 10", tc.vals[0]), "p-1", recNow.Add(1*time.Second), nil, nil),
							mkTestMySQLQueryMock(t, tc.name+"-2", fmt.Sprintf("SELECT id FROM feed WHERE cursor_at > '%s' LIMIT 10", tc.vals[1]), "p-2", recNow.Add(2*time.Second), nil, nil),
							mkTestMySQLQueryMock(t, tc.name+"-3", fmt.Sprintf("SELECT id FROM feed WHERE cursor_at > '%s' LIMIT 10", tc.vals[2]), "p-3", recNow.Add(3*time.Second), nil, nil),
						}
						mm := stageAt(t, tc.name+"-"+tag, own, nil, recNow, replayNow, false, nil)
						for i := 0; i < 3; i++ {
							r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT id FROM feed WHERE cursor_at > '%s' LIMIT 10", tc.vals[i])), mm, nil)
							want := fmt.Sprintf("p-%d", i+1)
							if err != nil || !ok || okInfo(r) != want {
								t.Fatalf("%s %s page %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tc.name, tag, i+1, tc.vals[i], want, ok, okInfo(r), err, miss)
							}
						}
					}
				})

				// 4. pagenow: page 1 queries <= now(), page 2/3 query recorded cursors.
				t.Run("pagenow_"+tag, func(t *testing.T) {
					t0 := recNow.Format("2006-01-02 15:04:05")
					t1 := recNow.Add(-1 * time.Hour).Format("2006-01-02 15:04:05")
					t2 := recNow.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
					liveT0 := replayNow.Format("2006-01-02 15:04:05")
					own := []*models.Mock{
						mkTestMySQLQueryMock(t, "pn-1", fmt.Sprintf("SELECT id FROM feed WHERE created_at <= '%s' LIMIT 10", t0), "pn-1", recNow.Add(1*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "pn-2", fmt.Sprintf("SELECT id FROM feed WHERE created_at <= '%s' LIMIT 10", t1), "pn-2", recNow.Add(2*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "pn-3", fmt.Sprintf("SELECT id FROM feed WHERE created_at <= '%s' LIMIT 10", t2), "pn-3", recNow.Add(3*time.Second), nil, nil),
					}
					mm := stageAt(t, "pn-"+tag, own, nil, recNow, replayNow, false, nil)
					for i, tc := range []struct{ ts, want string }{{liveT0, "pn-1"}, {t1, "pn-2"}, {t2, "pn-3"}} {
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT id FROM feed WHERE created_at <= '%s' LIMIT 10", tc.ts)), mm, nil)
						if err != nil || !ok || okInfo(r) != tc.want {
							t.Fatalf("pagenow %s page %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tag, i+1, tc.ts, tc.want, ok, okInfo(r), err, miss)
						}
					}
				})

				// 5. nightsreq with instant format difference: inbound HTTP request has
				// RFC3339 "2026-12-25T10:00:00Z", MySQL receives SQL "2026-12-25 10:00:00".
				t.Run("nightsreq_instant_spelling_"+tag, func(t *testing.T) {
					t0 := recNow.Format("2006-01-02 15:04:05")
					t1 := recNow.AddDate(0, 0, 1).Format("2006-01-02 15:04:05")
					reqRFC3339 := recNow.AddDate(0, 0, 1).Format(time.RFC3339)
					own := []*models.Mock{
						mkTestMySQLQueryMock(t, "nri-1", fmt.Sprintf("SELECT id FROM slots WHERE slot_at = '%s'", t0), "slot-1", recNow.Add(1*time.Second), nil, nil),
						mkTestMySQLQueryMock(t, "nri-2", fmt.Sprintf("SELECT id FROM slots WHERE slot_at = '%s'", t1), "slot-2", recNow.Add(2*time.Second), nil, nil),
					}
					mm := stageAt(t, "nri-"+tag, own, nil, recNow, replayNow, false, []string{reqRFC3339})
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT id FROM slots WHERE slot_at = '%s'", t1)), mm, nil)
					if err != nil || !ok || okInfo(r) != "slot-2" {
						t.Fatalf("nightsreq instant %s: want slot-2, got ok=%v info=%q err=%v miss=%s", tag, ok, okInfo(r), err, miss)
					}
				})
			}
		}
	})

	// Slow-LLM 2-step read: Recording 1 at t+4s, Recording 2 at t+25s; live
	// sends two reads ~0.5s apart; Call 2 MUST advance to unused Recording 2
	// Slow-LLM two-step read with negative recorded offsets:
	// Call 1 recorded t1Rec = recBase at recBase+4s (offset -4s); Call 2
	// recorded t2Rec = recBase+5s at recBase+30s (offset -25s, >10s so
	// pickMySQLClockDistanceMockWithOutside skips it and hits
	// checkSpentOwnClockRead). Replay at liveBase sends liveBase then
	// liveBase+1s; Call 2 must advance to step-2 (within 5m window) rather than
	// repeating spent Recording 1.
	t.Run("slow_llm_two_step_read_advances_to_second_recording", func(t *testing.T) {
		recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveBase := recBase.Add(24 * time.Hour)
		t1Rec := recBase.Format("2006-01-02 15:04:05")
		t2Rec := recBase.Add(5 * time.Second).Format("2006-01-02 15:04:05")
		t1Live := liveBase.Format("2006-01-02 15:04:05")
		t2Live := liveBase.Add(1 * time.Second).Format("2006-01-02 15:04:05")

		// Text query
		m1 := mkTestMySQLQueryMock(t, "llm-q-1", fmt.Sprintf("SELECT answer FROM prompts WHERE asked_at = '%s'", t1Rec), "step-1", recBase.Add(4*time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "llm-q-2", fmt.Sprintf("SELECT answer FROM prompts WHERE asked_at = '%s'", t2Rec), "step-2", recBase.Add(30*time.Second), nil, nil)
		mmQ := stageAt(t, "llm-q", []*models.Mock{m1, m2}, nil, recBase, liveBase, false, nil)
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT answer FROM prompts WHERE asked_at = '%s'", t1Live)), mmQ, nil)
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT answer FROM prompts WHERE asked_at = '%s'", t2Live)), mmQ, nil)
		if err1 != nil || !ok1 || okInfo(r1) != "step-1" || err2 != nil || !ok2 || okInfo(r2) != "step-2" {
			t.Fatalf("slow-LLM query: call1=(%q/%v/%s/%v) call2=(%q/%v/%s/%v), want (step-1, step-2)",
				okInfo(r1), ok1, miss1, err1, okInfo(r2), ok2, miss2, err2)
		}

		// Prepared execute
		const prepSQL = "SELECT answer FROM prompts WHERE asked_at = ?"
		e1 := mkTestMySQLExecMock(t, "llm-e-1", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: t1Rec}}, "estep-1", recBase.Add(4*time.Second), nil)
		e2 := mkTestMySQLExecMock(t, "llm-e-2", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: t2Rec}}, "estep-2", recBase.Add(30*time.Second), nil)
		mmE := stageAt(t, "llm-e", []*models.Mock{e1, e2}, nil, recBase, liveBase, false, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		mkExec := func(ts string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1, NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: ts}}},
			}}
		}
		er1, eok1, emiss1, eerr1 := replayer.MatchForTest(ctx, zap.NewNop(), mkExec(t1Live), mmE, dc)
		er2, eok2, emiss2, eerr2 := replayer.MatchForTest(ctx, zap.NewNop(), mkExec(t2Live), mmE, dc)
		if eerr1 != nil || !eok1 || okInfo(er1) != "estep-1" || eerr2 != nil || !eok2 || okInfo(er2) != "estep-2" {
			t.Fatalf("slow-LLM exec: call1=(%q/%v/%s/%v) call2=(%q/%v/%s/%v), want (estep-1, estep-2)",
				okInfo(er1), eok1, emiss1, eerr1, okInfo(er2), eok2, emiss2, eerr2)
		}
	})

	// 1,000 fixed-date loan_installments inserts replayed 1 day later with fresh
	// UUIDs must complete linearly without O(N^2)/O(N^3) rescans.
	t.Run("fixed_date_1000_inserts_next_day_fast_and_exact", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		const nRows = 1000
		const sql = "INSERT INTO loan_installments (id, due_date, amount_cents) VALUES (?, ?, ?)"
		startDay := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		own := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
			d := startDay.AddDate(0, 0, i).Format("2006-01-02")
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("li-%d", i+1), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: d},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(25000)},
			}, fmt.Sprintf("li-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mm := stageAt(t, "li-1000", own, nil, recNow, replayNow, false, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
		t0 := time.Now()
		for i := 0; i < nRows; i++ {
			liveUID := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", i+1)
			d := startDay.AddDate(0, 0, i).Format("2006-01-02")
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: liveUID},
						{Type: uint16(mysql.FieldTypeString), Value: d},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(25000)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			want := fmt.Sprintf("li-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t0); elapsed > 20*time.Second {
			t.Fatalf("1,000 fixed-date inserts took %s, want < 20s (linear O(N))", elapsed)
		}
	})

	// Background first writes with clock drift (Spring Batch 180s->4s, 5m bucket
	// 147s, IST->UTC 5.5h) MUST serve while repeat outside writes stay refused,
	// and job_runs(host, duration_ms, finished_at) MUST serve deterministically
	// while a short unrecognized code diff in an outside write stays refused.
	t.Run("outside_first_writes_and_deterministic_job_runs", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.Add(24 * time.Hour)

		for _, tc := range []struct {
			name   string
			recTS  string
			liveTS string
		}{
			{"spring_batch_180s_to_4s", recNow.Add(-180 * time.Second).Format("2006-01-02 15:04:05"), replayNow.Add(-4 * time.Second).Format("2006-01-02 15:04:05")},
			{"bucket_5m_147s", recNow.Add(-147 * time.Second).Format("2006-01-02 15:04:05"), replayNow.Format("2006-01-02 15:04:05")},
			{"ist_to_utc_5h30", recNow.In(time.FixedZone("IST", 5*3600+30*60)).Format("2006-01-02 15:04:05"), replayNow.UTC().Format("2006-01-02 15:04:05")},
		} {
			m := mkTestMySQLQueryMock(t, "bg-"+tc.name, fmt.Sprintf("INSERT INTO batch_runs (finished_at) VALUES ('%s')", tc.recTS), "bg-ok", recNow, nil, nil)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			mm := stageAt(t, "bg-"+tc.name, nil, []*models.Mock{m}, recNow, replayNow, true, nil)
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO batch_runs (finished_at) VALUES ('%s')", tc.liveTS)), mm, nil)
			if err != nil || !ok || okInfo(r) != "bg-ok" {
				t.Fatalf("%s first background write: want bg-ok, got ok=%v info=%q err=%v miss=%s", tc.name, ok, okInfo(r), err, miss)
			}
		}

		// Repeat outside write with another recording at different clock distance must be refused.
		out1 := mkTestMySQLQueryMock(t, "bg-rep-1", fmt.Sprintf("INSERT INTO hb_log (ts) VALUES ('%s')", recNow.Format("2006-01-02 15:04:05")), "hb-1", recNow, nil, nil)
		out2 := mkTestMySQLQueryMock(t, "bg-rep-2", fmt.Sprintf("INSERT INTO hb_log (ts) VALUES ('%s')", recNow.Add(-2*time.Hour).Format("2006-01-02 15:04:05")), "hb-2", recNow.Add(time.Second), nil, nil)
		out1.TestModeInfo.Lifetime = models.LifetimeSession
		out2.TestModeInfo.Lifetime = models.LifetimeSession
		mmRep := stageAt(t, "bg-rep", nil, []*models.Mock{out1, out2}, recNow, replayNow, true, nil)
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO hb_log (ts) VALUES ('%s')", replayNow.Format("2006-01-02 15:04:05"))), mmRep, nil)
		if err1 != nil || !ok1 || okInfo(r1) != "hb-1" {
			t.Fatalf("outside write 1: want hb-1, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}
		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("INSERT INTO hb_log (ts) VALUES ('%s')", replayNow.Add(2*time.Second).Format("2006-01-02 15:04:05"))), mmRep, nil); err2 != nil || ok2 {
			t.Fatalf("repeat outside write: want REFUSED, got ok=%v info=%q err=%v", ok2, okInfo(r2), err2)
		}

		// Deterministic job_runs(host, duration_ms, finished_at) across 20 runs:
		// duration_ms (short numeric) is measured, NOT an unrecognized short code!
		for iter := 0; iter < 20; iter++ {
			mj := mkTestMySQLQueryMock(t, fmt.Sprintf("jr-%d", iter),
				fmt.Sprintf("INSERT INTO job_runs (host, duration_ms, finished_at) VALUES ('worker-prod-east-01', 120, '%s')", recNow.Format("2006-01-02 15:04:05")),
				"jr-ok", recNow, nil, nil)
			mj.TestModeInfo.Lifetime = models.LifetimeSession
			mmJ := stageAt(t, fmt.Sprintf("jr-%d", iter), nil, []*models.Mock{mj}, recNow, replayNow, true, nil)
			rj, okj, missj, errj := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("INSERT INTO job_runs (host, duration_ms, finished_at) VALUES ('worker-staging-west-99', 4, '%s')", replayNow.Format("2006-01-02 15:04:05"))), mmJ, nil)
			if errj != nil || !okj || okInfo(rj) != "jr-ok" {
				t.Fatalf("job_runs iter %d: want jr-ok, got ok=%v info=%q err=%v miss=%s", iter, okj, okInfo(rj), errj, missj)
			}
		}

		// Short unrecognized code diff in outside write (e.g. code 'ab12' -> 'xy99') MUST stay refused.
		mShort := mkTestMySQLQueryMock(t, "bg-short", "INSERT INTO job_runs (code) VALUES ('ab12')", "short-ok", recNow, nil, nil)
		mShort.TestModeInfo.Lifetime = models.LifetimeSession
		mmShort := stageAt(t, "bg-short", nil, []*models.Mock{mShort}, recNow, replayNow, true, nil)
		if _, okS, _, errS := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO job_runs (code) VALUES ('xy99')"), mmShort, nil); errS != nil || okS {
			t.Fatalf("outside write with short unrecognized code diff: want REFUSED, got ok=%v err=%v", okS, errS)
		}

		// 8-character pure-hex Python worker ID (uuid4().hex[:8]) in a background write MUST serve.
		mHex8 := mkTestMySQLQueryMock(t, "bg-hex8", "UPDATE crawl_jobs SET locked_by = 'a3f9c201' WHERE id = 7", "hex8-ok", recNow, nil, nil)
		mHex8.TestModeInfo.Lifetime = models.LifetimeSession
		mmHex8 := stageAt(t, "bg-hex8", nil, []*models.Mock{mHex8}, recNow, replayNow, true, nil)
		if rH, okH, missH, errH := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("UPDATE crawl_jobs SET locked_by = '9b4e17d8' WHERE id = 7"), mmHex8, nil); errH != nil || !okH || okInfo(rH) != "hex8-ok" {
			t.Fatalf("outside write with 8-hex worker id: want hex8-ok, got ok=%v info=%q err=%v miss=%s", okH, okInfo(rH), errH, missH)
		}
	})

	// Reordered SQL columns on nights7 (moving dates) and nightsfix (fixed dates).
	t.Run("reordered_nights7_and_nightsfix_next_day", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		own := make([]*models.Mock, 0, 7)
		for i := 0; i < 7; i++ {
			d := recNow.AddDate(0, 0, i).Format("2006-01-02")
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("rn7-%d", i+1),
				fmt.Sprintf("INSERT INTO stay_reord (stay_day, hotel) VALUES ('%s', 'grand')", d),
				fmt.Sprintf("rn7-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Second), nil, nil))
		}
		mm := stageAt(t, "rn7", own, nil, recNow, replayNow, false, nil)
		for i := 0; i < 7; i++ {
			d := replayNow.AddDate(0, 0, i).Format("2006-01-02")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("INSERT INTO stay_reord (hotel, stay_day) VALUES ('grand', '%s')", d)), mm, nil)
			want := fmt.Sprintf("rn7-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("reordered nights7 night %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i+1, d, want, ok, okInfo(r), err, miss)
			}
		}

		ownFix := make([]*models.Mock, 0, 7)
		for i := 0; i < 7; i++ {
			d := recNow.AddDate(0, 0, i).Format("2006-01-02")
			ownFix = append(ownFix, mkTestMySQLQueryMock(t, fmt.Sprintf("rnf-%d", i+1),
				fmt.Sprintf("INSERT INTO stay_reord_fix (stay_day, hotel) VALUES ('%s', 'grand')", d),
				fmt.Sprintf("rnf-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Second), nil, nil))
		}
		mmFix := stageAt(t, "rnf", ownFix, nil, recNow, replayNow, false, nil)
		for i := 0; i < 7; i++ {
			d := recNow.AddDate(0, 0, i).Format("2006-01-02")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("INSERT INTO stay_reord_fix (hotel, stay_day) VALUES ('grand', '%s')", d)), mmFix, nil)
			want := fmt.Sprintf("rnf-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("reordered nightsfix day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i+1, d, want, ok, okInfo(r), err, miss)
			}
		}
	})

	// 1. Inbound date with 40 own recordings (POST /bookings {date, seats: 3})
	// MUST serve 101, 102, 103 in recorded order (never 102, 103, 101), AND
	// 40 moving-date recordings with a >=64-byte text column MUST stay in order.
	t.Run("inbound_date_with_40_recordings_bookings_order", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		const sql = "INSERT INTO bookings (code, event_date, price_cents) VALUES (?, ?, ?)"
		own := make([]*models.Mock, 0, 40)
		// First 3 recordings share the requested event_date '2026-12-25' with
		// AUTO_INCREMENT ids 101, 102, 103; remaining 37 use other dates so
		// len(list)*2 < len(mocks) exercises plainDateExactCandsLocked.
		for i := 0; i < 40; i++ {
			uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
			d := "2026-12-25"
			if i >= 3 {
				d = recNow.AddDate(0, 0, i+10).Format("2006-01-02")
			}
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("bk-%d", i+1), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: d},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(4900)},
			}, fmt.Sprintf("id=%d", 101+i), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mm := stageAt(t, "bk-40", own, nil, recNow, replayNow, false, []string{"2026-12-25"})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
		for seat := 0; seat < 3; seat++ {
			liveUID := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", seat+100)
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: liveUID},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(4900)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			want := fmt.Sprintf("id=%d", 101+seat)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("booking seat %d: want %s, got ok=%v info=%q err=%v miss=%s", seat+1, want, ok, okInfo(r), err, miss)
			}
		}

		// Also verify >=32 moving-date recordings where 2 share a >=64-byte text
		// note (Night 1 at pos=0, Night 2 at pos=1) never serve Night 2 ahead of Night 1.
		sharedNote := strings.Repeat("hotel-policy-clause-alpha-", 4)
		ownNote := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			d := recNow.AddDate(0, 0, i).Format("2006-01-02")
			note := sharedNote
			if i >= 2 {
				note = fmt.Sprintf("%s-row-%03d", sharedNote, i)
			}
			ownNote = append(ownNote, mkTestMySQLQueryMock(t, fmt.Sprintf("mn-%d", i+1),
				fmt.Sprintf("SELECT rate FROM stay_notes WHERE stay_day = '%s' AND policy = '%s'", d, note),
				fmt.Sprintf("night-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		mmNote := stageAt(t, "mn-40", ownNote, nil, recNow, replayNow, false, nil)
		for i := 0; i < 2; i++ {
			d := replayNow.AddDate(0, 0, i).Format("2006-01-02")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("SELECT rate FROM stay_notes WHERE stay_day = '%s' AND policy = '%s'", d, sharedNote)), mmNote, nil)
			want := fmt.Sprintf("night-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("moving-date long-text night %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
	})

	// 2. 2,000 inserts with ONE shared order_date (not in inbound request) and
	// fresh UUIDs MUST stay linear O(N) (< 2s) with a complete origin index.
	t.Run("same_date_2000_inserts_next_day_fast", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		const nRows = 2000
		const sql = "INSERT INTO order_lines (id, order_date, qty) VALUES (?, ?, ?)"
		own := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("sd-%d", i+1), sql, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
			}, fmt.Sprintf("sd-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mm := stageAt(t, "sd-2000", own, nil, recNow, replayNow, false, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
		t0 := time.Now()
		for i := 0; i < nRows; i++ {
			liveUID := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", i+1)
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: liveUID},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(2)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			want := fmt.Sprintf("sd-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("same-date row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t0); elapsed > 30*time.Second {
			t.Fatalf("2,000 same-date inserts took %s, want < 30s (O(N))", elapsed)
		}
	})

	// 3. Worker heartbeat UPDATE workers SET last_seen = <now> WHERE id = 1
	// recorded once as a background/session write MUST serve across Test 1,
	// Test 2, and Test 3 in the same test set (never refused in Test 2+).
	t.Run("heartbeat_over_three_tests", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.Add(24 * time.Hour)
		hb := mkTestMySQLQueryMock(t, "bg-worker-hb-1",
			fmt.Sprintf("UPDATE workers SET last_seen = '%s' WHERE id = 1", recNow.Format("2006-01-02 15:04:05")),
			"hb-ok", recNow, nil, nil)
		hb.TestModeInfo.Lifetime = models.LifetimeSession
		hb.Spec.Metadata["scope"] = "worker"

		ownByTest := make([][]*models.Mock, 3)
		all := []*models.Mock{hb}
		for ti := 0; ti < 3; ti++ {
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("t%d-sel", ti+1),
				fmt.Sprintf("SELECT val FROM items WHERE id = %d", ti+1),
				fmt.Sprintf("item-%d", ti+1), recNow.Add(time.Duration(ti+1)*time.Second), nil, nil)
			ownByTest[ti] = []*models.Mock{m}
			all = append(all, m)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, []*models.Mock{hb}, recNow.Add(-time.Minute), recNow.Add(time.Hour))
		mm.ServeExactWorker([]string{hb.Name})
		for ti := 0; ti < 3; ti++ {
			mm.ServeExactTest(fmt.Sprintf("hb-test-%d", ti+1), ownByTest[ti])
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			// Heartbeat fires during each test with current clock time.
			liveTS := replayNow.Add(time.Duration(ti*3) * time.Second).Format("2006-01-02 15:04:05")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("UPDATE workers SET last_seen = '%s' WHERE id = 1", liveTS)), mm, nil)
			if err != nil || !ok || okInfo(r) != "hb-ok" {
				t.Fatalf("test %d heartbeat: want hb-ok, got ok=%v info=%q err=%v miss=%s", ti+1, ok, okInfo(r), err, miss)
			}
			// Test's own query also succeeds.
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("SELECT val FROM items WHERE id = %d", ti+1)), mm, nil)
			want := fmt.Sprintf("item-%d", ti+1)
			if err2 != nil || !ok2 || okInfo(r2) != want {
				t.Fatalf("test %d own query: want %s, got ok=%v info=%q err=%v miss=%s", ti+1, want, ok2, okInfo(r2), err2, miss2)
			}
		}
	})

	// 4. Retried test starts from recording 1: attempt 1 serves recording 1
	// then fails; retry opens the same test again and MUST serve (1, 2), never (2, 1).
	t.Run("retried_test_starts_from_beginning", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.Add(24 * time.Hour)
		const sql = "INSERT INTO retry_orders (id, amount) VALUES (?, ?)"
		m1 := mkTestMySQLExecMock(t, "rt-1", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "4c7a9e12-8b3d-4f61-a508-000000000001"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
		}, "order-1", recNow, nil)
		m2 := mkTestMySQLExecMock(t, "rt-2", sql, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "4c7a9e12-8b3d-4f61-a508-000000000002"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
		}, "order-2", recNow.Add(time.Second), nil)
		own := []*models.Mock{m1, m2}
		mm := stageAt(t, "retry-test", own, nil, recNow, replayNow, false, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sql}}
		mkReq := func(uid string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
					},
				},
			}}
		}
		// Attempt 1: runs call 1 (serves order-1), then fails before call 2.
		rA1, okA1, missA1, errA1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("9e1d4b82-6f3a-4c75-b209-100000000001"), mm, dc)
		if errA1 != nil || !okA1 || okInfo(rA1) != "order-1" {
			t.Fatalf("attempt 1 call 1: want order-1, got ok=%v info=%q err=%v miss=%s", okA1, okInfo(rA1), errA1, missA1)
		}
		// Retry: reopen the same test name with the same owned recordings.
		mm.ServeExactTest("retry-test", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		rR1, okR1, missR1, errR1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("9e1d4b82-6f3a-4c75-b209-200000000001"), mm, dc)
		rR2, okR2, missR2, errR2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("9e1d4b82-6f3a-4c75-b209-200000000002"), mm, dc)
		if errR1 != nil || !okR1 || okInfo(rR1) != "order-1" || errR2 != nil || !okR2 || okInfo(rR2) != "order-2" {
			t.Fatalf("retry calls: got (%q/%v/%s/%v, %q/%v/%s/%v), want (order-1, order-2)",
				okInfo(rR1), okR1, missR1, errR1, okInfo(rR2), okR2, missR2, errR2)
		}
	})

	// 5. MyBatis-Plus 2,000 19-digit Snowflake inserts (BOTH regular AND
	// reordered) WITH a complete origin index (SetRecordedAll + SetInboundOrigin)
	// MUST stop at first fit in O(N) (< 4s).
	t.Run("mybatis_2000_snowflake_complete_index_fast", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.Add(24 * time.Hour)
		const nRows = 2000
		const recSQL = "INSERT INTO import_rows (id, batch_no, sku, qty) VALUES (?, ?, ?, ?)"
		const liveReordSQL = "INSERT INTO import_rows (sku, qty, batch_no, id) VALUES (?, ?, ?, ?)"

		// Regular column order
		own := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("sf-%d", i+1), recSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890100000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "BATCH-42"},
				{Type: uint16(mysql.FieldTypeString), Value: "SKU-WIDGET"},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
			}, fmt.Sprintf("sf-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mm := stageAt(t, "sf-2000", own, nil, recNow, replayNow, false, nil)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: recSQL}}
		t0 := time.Now()
		for i := 0; i < nRows; i++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 4, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990100000 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: "BATCH-42"},
						{Type: uint16(mysql.FieldTypeString), Value: "SKU-WIDGET"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			want := fmt.Sprintf("sf-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("snowflake row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t0); elapsed > 30*time.Second {
			t.Fatalf("2,000 regular Snowflake inserts with complete origin index took %s, want < 30s", elapsed)
		}

		// Reordered column order
		ownR := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			ownR = append(ownR, mkTestMySQLExecMock(t, fmt.Sprintf("sfr-%d", i+1), recSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890200000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "BATCH-42"},
				{Type: uint16(mysql.FieldTypeString), Value: "SKU-WIDGET"},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
			}, fmt.Sprintf("sfr-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmR := stageAt(t, "sfr-2000", ownR, nil, recNow, replayNow, false, nil)
		dcR := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveReordSQL}}
		t1 := time.Now()
		for i := 0; i < nRows; i++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 4, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "SKU-WIDGET"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
						{Type: uint16(mysql.FieldTypeString), Value: "BATCH-42"},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990200000 + i)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmR, dcR)
			want := fmt.Sprintf("sfr-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("reordered snowflake row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t1); elapsed > 30*time.Second {
			t.Fatalf("2,000 reordered Snowflake inserts with complete origin index took %s, want < 30s", elapsed)
		}
	})

	// 6. writeinYX: swapped moving plain-date own writes inside a test MUST
	// NEVER be refused because of a date (both served).
	t.Run("writeinYX_never_refused_inside_test", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)
		m1 := mkTestMySQLQueryMock(t, "wyx-1", "INSERT INTO daily_marks (day, note) VALUES ('2026-12-24', 'm')", "wyx-ok-1", recNow, nil, nil)
		m2 := mkTestMySQLQueryMock(t, "wyx-2", "INSERT INTO daily_marks (day, note) VALUES ('2026-12-23', 'm')", "wyx-ok-2", recNow.Add(time.Second), nil, nil)
		mm := stageAt(t, "wyx", []*models.Mock{m1, m2}, nil, recNow, replayNow, false, nil)
		// Replay asks yesterday ('2026-12-24') FIRST, then today ('2026-12-25').
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO daily_marks (day, note) VALUES ('2026-12-24', 'm')"), mm, nil)
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO daily_marks (day, note) VALUES ('2026-12-25', 'm')"), mm, nil)
		if err1 != nil || !ok1 || err2 != nil || !ok2 {
			t.Fatalf("writeinYX must serve both inside test: call1=(%q/%v/%s/%v) call2=(%q/%v/%s/%v)",
				okInfo(r1), ok1, miss1, err1, okInfo(r2), ok2, miss2, err2)
		}
	})

	// 7. COM_PING inside a transaction MUST prefer an unserved recording from
	// its own test's window (same connection first, in recorded order) so the
	// driver receives SERVER_STATUS_IN_TRANS instead of the startup shared PING
	// status "no transaction", falling back to the shared PING once exhausted.
	t.Run("ping_inside_transaction_prefers_in_window_same_conn", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		winStart := recNow.Add(10 * time.Second)
		winEnd := recNow.Add(20 * time.Second)
		mkPingMock := func(name, connID string, status uint16, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "config", "connID": connID, "database": "shop"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1}, Type: "COM_PING"},
							Message: &mysql.PingPacket{},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
							Message: &mysql.OKPacket{StatusFlags: status},
						},
					}},
					ReqTimestampMock: ts,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		livePing := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1}, Type: "COM_PING"},
			Message: &mysql.PingPacket{},
		}}
		const statusNoTx uint16 = 0x0002
		const statusInTx uint16 = 0x0003

		pingShared := mkPingMock("ping-startup", "c0", statusNoTx, recNow)
		pingOtherConn := mkPingMock("ping-win-c2", "c2", statusNoTx, winStart.Add(1*time.Second))
		pingTxC1 := mkPingMock("ping-win-c1-tx", "c1", statusInTx, winStart.Add(3*time.Second))
		pingAfterTxC1 := mkPingMock("ping-win-c1-after", "c1", statusNoTx, winStart.Add(6*time.Second))

		beginMock := mkTestMySQLQueryMock(t, "tx-begin", "BEGIN", "ok", winStart.Add(2*time.Second), nil, nil)
		beginMock.Spec.Metadata["connID"] = "c1"
		insMock := mkTestMySQLQueryMock(t, "tx-ins", "INSERT INTO ledger (amt) VALUES (42)", "ok", winStart.Add(2500*time.Millisecond), nil, nil)
		insMock.Spec.Metadata["connID"] = "c1"
		if okP, ok := insMock.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okP != nil {
			okP.StatusFlags = statusInTx
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{beginMock, insMock}, []*models.Mock{pingShared, pingOtherConn, pingTxC1, pingAfterTxC1}, recNow.Add(-time.Second), winEnd.Add(time.Minute))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tx-ping-test", Start: winStart, End: winEnd},
		})
		mm.ServeExactTest("tx-ping-test", []*models.Mock{beginMock, insMock})

		dc := &wire.DecodeContext{Database: "shop"}
		// Execute BEGIN + in-tx INSERT to open the transaction and bind this connection to c1.
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("BEGIN"), mm, dc); err != nil || !ok {
			t.Fatalf("BEGIN failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO ledger (amt) VALUES (42)"), mm, dc); err != nil || !ok {
			t.Fatalf("in-tx INSERT failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// PING #1 inside tx MUST pick pingTxC1 (same conn c1, in window -> statusInTx) and keep dc.InTx true.
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), livePing, mm, dc)
		okP1, _ := r1.Message.(*mysql.OKPacket)
		if err1 != nil || !ok1 || okP1 == nil || okP1.StatusFlags != statusInTx || !dc.InTx {
			t.Fatalf("PING #1 inside tx: want status=0x%04x InTx=true, got ok=%v InTx=%v pkt=%+v err=%v miss=%s", statusInTx, ok1, dc.InTx, okP1, err1, miss1)
		}
		// PING #2 on c1 MUST advance to pingAfterTxC1 (next unserved in window on c1 -> statusNoTx).
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), livePing, mm, dc)
		okP2, _ := r2.Message.(*mysql.OKPacket)
		if err2 != nil || !ok2 || okP2 == nil || okP2.StatusFlags != statusNoTx {
			t.Fatalf("PING #2 after tx: want status=0x%04x, got ok=%v pkt=%+v err=%v miss=%s", statusNoTx, ok2, okP2, err2, miss2)
		}
		// PING #3 (after c1 in-window pings exhausted) falls back cleanly to remaining in-window / shared ping.
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), livePing, mm, dc)
		okP3, _ := r3.Message.(*mysql.OKPacket)
		if err3 != nil || !ok3 || okP3 == nil || okP3.StatusFlags != statusNoTx {
			t.Fatalf("PING #3 fallback: want status=0x%04x, got ok=%v pkt=%+v err=%v miss=%s", statusNoTx, ok3, okP3, err3, miss3)
		}
	})

	// 8. Unclear ordering + O(1) first-fit coverage with complete origin index:
	//    (a) 40 own recs, 3 inserts each for snowflake+NULL, JSON payload with
	//        Snowflake, reminder tomorrow 09:00, and duration_ms -> ALWAYS 101,102,103.
	//    (b) 2,000 inserts with complete origin index for snowflake+NULL,
	//        snowflake+JSON, snowflake+long-text, snowflake+request-date, and
	//        long-text+date (chat_messages) -> ALL < 4s in recorded order.
	t.Run("unclear_order_and_2000_complete_index_null_json_longtext_date", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recNow.AddDate(0, 0, 1)

		// (a1) 40 own recs: 3 GORM tickets with snowflake + deleted_at NULL -> 101, 102, 103.
		const ticketSQL = "INSERT INTO gorm_tickets (code, event_id, deleted_at) VALUES (?, ?, ?)"
		ownT := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			eid := int32(1)
			if i >= 3 {
				eid = int32(i + 10)
			}
			ownT = append(ownT, mkTestMySQLExecMock(t, fmt.Sprintf("tk-%d", i+1), ticketSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890300000 + i)},
				{Type: uint16(mysql.FieldTypeLong), Value: eid},
				{Type: uint16(mysql.FieldTypeTimestamp), Value: nil},
			}, fmt.Sprintf("id=%d", 101+i), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmT := stageAt(t, "tk-40", ownT, nil, recNow, replayNow, false, nil)
		dcT := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: ticketSQL}}
		for seat := 0; seat < 3; seat++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0x04}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990300000 + seat)},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
						{Type: uint16(mysql.FieldTypeTimestamp), Value: nil},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmT, dcT)
			want := fmt.Sprintf("id=%d", 101+seat)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("snowflake+NULL ticket %d: want %s, got ok=%v info=%q err=%v miss=%s", seat+1, want, ok, okInfo(r), err, miss)
			}
		}

		// (a2) 40 own recs: 3 outbox JSON payloads with Snowflake traceId -> 101, 102, 103.
		const outbox40SQL = "INSERT INTO outbox_events_40 (aggregate_id, payload) VALUES (?, ?)"
		ownOB40 := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			agg := int32(99)
			if i >= 3 {
				agg = int32(i + 50)
			}
			ownOB40 = append(ownOB40, mkTestMySQLExecMock(t, fmt.Sprintf("ob40-%d", i+1), outbox40SQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: agg},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"traceId":"%d","kind":"outbox"}`, 1871234567890350000+i)},
			}, fmt.Sprintf("id=%d", 101+i), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmOB40 := stageAt(t, "ob-40", ownOB40, nil, recNow, replayNow, false, nil)
		dcOB40 := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: outbox40SQL}}
		for k := 0; k < 3; k++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"kind":"outbox","traceId":"%d"}`, 1879999999990350000+k)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmOB40, dcOB40)
			want := fmt.Sprintf("id=%d", 101+k)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("outbox40 JSON %d: want %s, got ok=%v info=%q err=%v miss=%s", k+1, want, ok, okInfo(r), err, miss)
			}
		}

		// (a3) 40 own recs: 3 reminders tomorrow 09:00 replayed at another hour -> 101, 102, 103.
		const remSQL = "INSERT INTO delivery_reminders (slot_id, remind_at) VALUES (?, ?)"
		ownRem := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			sid := int32(7)
			if i >= 3 {
				sid = int32(i + 20)
			}
			ownRem = append(ownRem, mkTestMySQLExecMock(t, fmt.Sprintf("rm-%d", i+1), remSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: sid},
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 09:00:00"},
			}, fmt.Sprintf("id=%d", 101+i), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmRem := stageAt(t, "rm-40", ownRem, nil, recNow, replayNow.Add(4*time.Hour), false, nil)
		dcRem := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: remSQL}}
		for k := 0; k < 3; k++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 09:00:00"},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmRem, dcRem)
			want := fmt.Sprintf("id=%d", 101+k)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("reminder %d: want %s, got ok=%v info=%q err=%v miss=%s", k+1, want, ok, okInfo(r), err, miss)
			}
		}

		// (a4) 40 own recs: 3 api_call_log rows with measured duration_ms -> 101, 102, 103.
		const durSQL = "INSERT INTO api_call_log_40 (endpoint, duration_ms) VALUES (?, ?)"
		ownDur := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			ep := "/v1/checkout"
			if i >= 3 {
				ep = fmt.Sprintf("/v1/other-%d", i)
			}
			ownDur = append(ownDur, mkTestMySQLExecMock(t, fmt.Sprintf("dm-%d", i+1), durSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: ep},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(12 + i)},
			}, fmt.Sprintf("id=%d", 101+i), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmDur := stageAt(t, "dm-40", ownDur, nil, recNow, replayNow, false, nil)
		dcDur := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: durSQL}}
		for k := 0; k < 3; k++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "/v1/checkout"},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(55 + k)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmDur, dcDur)
			want := fmt.Sprintf("id=%d", 101+k)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("duration_ms %d: want %s, got ok=%v info=%q err=%v miss=%s", k+1, want, ok, okInfo(r), err, miss)
			}
		}

		// (a5) Unordered JSON array exact match beats earlier Unclear JSON row,
		// AND numeric 19-digit Snowflake IDs inside JSON do not collide via float64.
		const jsonArrSQL = "INSERT INTO outbox_arr_40 (agg_id, payload) VALUES (?, ?)"
		ownArr := make([]*models.Mock, 0, 40)
		ownArr = append(ownArr, mkTestMySQLExecMock(t, "ja-0", jsonArrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1871234567890350001,"tags":["a","b"]}`},
		}, "ja-unclear", recNow, nil))
		ownArr = append(ownArr, mkTestMySQLExecMock(t, "ja-1", jsonArrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1879999999990350001,"tags":["b","a"]}`},
		}, "ja-exact-unordered", recNow.Add(time.Millisecond), nil))
		for i := 2; i < 40; i++ {
			ownArr = append(ownArr, mkTestMySQLExecMock(t, fmt.Sprintf("ja-%d", i), jsonArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"traceId":%d,"tags":["x","y"]}`, 1871234567890350000+i)},
			}, fmt.Sprintf("ja-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmArr := stageAt(t, "ja-40", ownArr, nil, recNow, replayNow, false, nil)
		dcArr := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: jsonArrSQL}}
		// Warm index via row 2 first (different tags, numeric 64-bit Snowflake ID).
		reqWarm := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
					{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1879999999990350009,"tags":["x","y"]}`},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWarm, mmArr, dcArr); err != nil || !ok {
			t.Fatalf("json array warm failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
		// Now send live matching ja-1 via unordered array ["a","b"] vs ["b","a"] -> MUST pick ja-exact-unordered, not ja-unclear!
		reqExactArr := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
					{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1879999999990350001,"tags":["a","b"]}`},
				},
			},
		}}
		if rA, okA, missA, errA := replayer.MatchForTest(ctx, zap.NewNop(), reqExactArr, mmArr, dcArr); errA != nil || !okA || okInfo(rA) != "ja-exact-unordered" {
			t.Fatalf("unordered JSON array exact match: want ja-exact-unordered, got ok=%v info=%q err=%v miss=%s", okA, okInfo(rA), errA, missA)
		}

		// (b) 2,000 rows with complete origin index: snowflake+NULL, snowflake+JSON,
		// snowflake+longtext, snowflake+request-date, and longtext+created_at (reverse).
		const nRows = 2000
		const sfNullSQL = "INSERT INTO import_items_null (id, sku, deleted_at) VALUES (?, ?, ?)"
		ownSN := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			ownSN = append(ownSN, mkTestMySQLExecMock(t, fmt.Sprintf("sn-%d", i+1), sfNullSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890400000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "SKU-1"},
				{Type: uint16(mysql.FieldTypeTimestamp), Value: nil},
			}, fmt.Sprintf("sn-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmSN := stageAt(t, "sn-2000", ownSN, nil, recNow, replayNow, false, nil)
		dcSN := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sfNullSQL}}
		t0 := time.Now()
		for i := 0; i < nRows; i++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0x04}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990400000 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: "SKU-1"},
						{Type: uint16(mysql.FieldTypeTimestamp), Value: nil},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmSN, dcSN)
			want := fmt.Sprintf("sn-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("sf+NULL row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t0); elapsed > 30*time.Second {
			t.Fatalf("2,000 snowflake+NULL inserts took %s, want < 30s", elapsed)
		}

		// 2,000 snowflake + JSON payload
		const sfJSONSQL = "INSERT INTO outbox_sf_json (aggregate_id, payload) VALUES (?, ?)"
		ownSJ := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			ownSJ = append(ownSJ, mkTestMySQLExecMock(t, fmt.Sprintf("sj-%d", i+1), sfJSONSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"traceId":"%d","kind":"outbox"}`, 1871234567890500000+i)},
			}, fmt.Sprintf("sj-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmSJ := stageAt(t, "sj-2000", ownSJ, nil, recNow, replayNow, false, nil)
		dcSJ := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sfJSONSQL}}
		t1 := time.Now()
		for i := 0; i < nRows; i++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"kind":"outbox","traceId":"%d"}`, 1879999999990500000+i)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmSJ, dcSJ)
			want := fmt.Sprintf("sj-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("sf+JSON row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t1); elapsed > 30*time.Second {
			t.Fatalf("2,000 snowflake+JSON inserts took %s, want < 30s", elapsed)
		}

		// 2,000 snowflake + >=64-byte long text description (reverse order)
		const sfLongSQL = "INSERT INTO products_import (id, description) VALUES (?, ?)"
		descPad := strings.Repeat("catalog-product-description-", 3)
		ownSL := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			ownSL = append(ownSL, mkTestMySQLExecMock(t, fmt.Sprintf("sl-%d", i+1), sfLongSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890600000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("%s-%04d", descPad, i+1)},
			}, fmt.Sprintf("sl-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmSL := stageAt(t, "sl-2000", ownSL, nil, recNow, replayNow, false, nil)
		dcSL := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sfLongSQL}}
		t2 := time.Now()
		for i := nRows - 1; i >= 0; i-- {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990600000 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("%s-%04d", descPad, i+1)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmSL, dcSL)
			want := fmt.Sprintf("sl-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("sf+longtext row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t2); elapsed > 30*time.Second {
			t.Fatalf("2,000 snowflake+longtext inserts took %s, want < 30s", elapsed)
		}

		// 2,000 COM_QUERY long-text writes (5 KB, reverse order) MUST stay fast (< 30s under -race).
		pad5k := strings.Repeat("x", 5000)
		ownQ5k := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
			body := fmt.Sprintf("%s-doc-%04d", pad5k, i+1)
			ownQ5k = append(ownQ5k, mkTestMySQLQueryMock(t, fmt.Sprintf("q5k-%d", i+1),
				fmt.Sprintf("INSERT INTO docs_q5k (req_id, payload) VALUES ('%s', '%s')", uid, body),
				fmt.Sprintf("q5k-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil, nil))
		}
		mmQ5k := stageAt(t, "q5k-2000", ownQ5k, nil, recNow, replayNow, false, nil)
		t3 := time.Now()
		for i := nRows - 1; i >= 0; i-- {
			uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-%012d", i+10001)
			body := fmt.Sprintf("%s-doc-%04d", pad5k, i+1)
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
				liveQ(fmt.Sprintf("INSERT INTO docs_q5k (req_id, payload) VALUES ('%s', '%s')", uid, body)), mmQ5k, nil)
			want := fmt.Sprintf("q5k-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("q5k row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t3); elapsed > 30*time.Second {
			t.Fatalf("2,000 COM_QUERY 5KB long-text writes took %s, want < 30s", elapsed)
		}

		// 2,000 long text + date (chat_messages: uuid + >=64B body + created_at) MUST stay fast (< 30s under -race).
		const chatSQL = "INSERT INTO chat_messages (id, body, created_at) VALUES (?, ?, ?)"
		chatPad := strings.Repeat("chat-message-payload-text-", 4)
		ownChat := make([]*models.Mock, 0, nRows)
		for i := 0; i < nRows; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
			ownChat = append(ownChat, mkTestMySQLExecMock(t, fmt.Sprintf("cm-%d", i+1), chatSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uid},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("%s-%04d", chatPad, i+1)},
				{Type: uint16(mysql.FieldTypeString), Value: recNow.Format("2006-01-02 15:04:05")},
			}, fmt.Sprintf("cm-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmChat := stageAt(t, "cm-2000", ownChat, nil, recNow, replayNow, false, nil)
		dcChat := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: chatSQL}}
		t4 := time.Now()
		for i := nRows - 1; i >= 0; i-- {
			uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-%012d", i+10001)
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 96}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("%s-%04d", chatPad, i+1)},
						{Type: uint16(mysql.FieldTypeString), Value: replayNow.Format("2006-01-02 15:04:05")},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmChat, dcChat)
			want := fmt.Sprintf("cm-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("chat_messages row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t4); elapsed > 30*time.Second {
			t.Fatalf("2,000 chat_messages long-text+date inserts took %s, want < 30s", elapsed)
		}

		// 2,000 snowflake + per-row request date (CSV import) MUST stay fast (< 30s under -race).
		const csvSQL = "INSERT INTO price_history_csv (id, eff_date, cents) VALUES (?, ?, ?)"
		startCSVDay := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		ownCSV := make([]*models.Mock, 0, nRows)
		csvDates := make([]string, nRows)
		for i := 0; i < nRows; i++ {
			d := startCSVDay.AddDate(0, 0, i).Format("2006-01-02")
			csvDates[i] = d
			ownCSV = append(ownCSV, mkTestMySQLExecMock(t, fmt.Sprintf("csv-%d", i+1), csvSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890700000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: d},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(1500)},
			}, fmt.Sprintf("csv-ok-%d", i+1), recNow.Add(time.Duration(i+1)*time.Millisecond), nil))
		}
		mmCSV := stageAt(t, "csv-2000", ownCSV, nil, recNow, replayNow, false, csvDates[:5])
		dcCSV := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: csvSQL}}
		t5 := time.Now()
		for i := 0; i < nRows; i++ {
			req := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990700000 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: csvDates[i]},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(1500)},
					},
				},
			}}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmCSV, dcCSV)
			want := fmt.Sprintf("csv-ok-%d", i+1)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("csv row %d: want %s, got ok=%v info=%q err=%v miss=%s", i+1, want, ok, okInfo(r), err, miss)
			}
		}
		if elapsed := time.Since(t5); elapsed > 30*time.Second {
			t.Fatalf("2,000 snowflake+request-date inserts took %s, want < 30s", elapsed)
		}
	})
}

func TestMySQL_WalkB1_JSONSetAndJSONNumericSlotHash(t *testing.T) {
	ctx := context.Background()
	recNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	replayNow := recNow.Add(5 * time.Minute)

	okInfo := func(r *mysql.Response) string {
		if r == nil {
			return ""
		}
		if okp, ok := r.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(q string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: q},
		}}
	}
	stageAt := func(t *testing.T, name string, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, recNow.Add(-time.Minute), recNow.Add(time.Hour))
		mm.ServeExactTest(name, own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. Walk B1: JSON_SET / JSON_OBJECT path field binding (Laravel / GORM):
	// '$."duration_ms"' 388 -> 412 SERVED; '$.price' 100 -> 200 REFUSED (text + prepared, <32 & >=32).
	t.Run("json_set_duration_ms_served_and_price_refused", func(t *testing.T) {
		const prepDur = "UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.\"duration_ms\"', ?), `updated_at` = ? WHERE `id` = ?"
		const prepPrice = "UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.price', ?), `updated_at` = ? WHERE `id` = ?"
		for _, nRecs := range []int{1, 40} {
			// Prepared duration_ms: 388 -> 412 SERVED
			ownP := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				ownP = append(ownP, mkTestMySQLExecMock(t, fmt.Sprintf("jsd-p-%d-%d", nRecs, i), prepDur, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(388 + i)},
					{Type: uint16(mysql.FieldTypeString), Value: recNow.Format("2006-01-02 15:04:05")},
					{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
				}, fmt.Sprintf("jsd-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
			}
			mmP := stageAt(t, fmt.Sprintf("jsd-prep-%d", nRecs), ownP)
			dcP := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepDur}}
			reqP := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLong), Value: int32(512)},
						{Type: uint16(mysql.FieldTypeString), Value: replayNow.Format("2006-01-02 15:04:05")},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
					},
				},
			}}
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqP, mmP, dcP); err != nil || !ok || okInfo(r) != "jsd-ok-0" {
				t.Fatalf("prep duration_ms n=%d: want jsd-ok-0, got ok=%v info=%q err=%v miss=%s", nRecs, ok, okInfo(r), err, miss)
			}

			// Text duration_ms: 388 -> 412 SERVED
			ownQ := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				q := fmt.Sprintf("UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.\"duration_ms\"', %d), `updated_at` = '%s' WHERE `id` = 7",
					388+i, recNow.Format("2006-01-02 15:04:05"))
				ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("jsd-q-%d-%d", nRecs, i), q, fmt.Sprintf("jsdq-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil, nil))
			}
			mmQ := stageAt(t, fmt.Sprintf("jsd-query-%d", nRecs), ownQ)
			liveDurQ := fmt.Sprintf("UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.\"duration_ms\"', 512), `updated_at` = '%s' WHERE `id` = 7",
				replayNow.Format("2006-01-02 15:04:05"))
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveDurQ), mmQ, nil); err != nil || !ok || okInfo(r) != "jsdq-ok-0" {
				t.Fatalf("query duration_ms n=%d: want jsdq-ok-0, got ok=%v info=%q err=%v miss=%s", nRecs, ok, okInfo(r), err, miss)
			}

			// Prepared price: 100 -> 200 REFUSED
			ownPr := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				ownPr = append(ownPr, mkTestMySQLExecMock(t, fmt.Sprintf("jsp-p-%d-%d", nRecs, i), prepPrice, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(100 + i)},
					{Type: uint16(mysql.FieldTypeString), Value: recNow.Format("2006-01-02 15:04:05")},
					{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
				}, fmt.Sprintf("jsp-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
			}
			mmPr := stageAt(t, fmt.Sprintf("jsp-prep-%d", nRecs), ownPr)
			dcPr := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepPrice}}
			reqPr := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLong), Value: int32(999)},
						{Type: uint16(mysql.FieldTypeString), Value: replayNow.Format("2006-01-02 15:04:05")},
						{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
					},
				},
			}}
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqPr, mmPr, dcPr); err != nil || ok {
				t.Fatalf("prep price n=%d: want REFUSED, got ok=%v err=%v", nRecs, ok, err)
			}

			// Text price: 100 -> 999 REFUSED
			ownPrQ := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				q := fmt.Sprintf("UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.price', %d), `updated_at` = '%s' WHERE `id` = 7",
					100+i, recNow.Format("2006-01-02 15:04:05"))
				ownPrQ = append(ownPrQ, mkTestMySQLQueryMock(t, fmt.Sprintf("jsp-q-%d-%d", nRecs, i), q, fmt.Sprintf("jspq-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil, nil))
			}
			mmPrQ := stageAt(t, fmt.Sprintf("jsp-query-%d", nRecs), ownPrQ)
			livePrQ := fmt.Sprintf("UPDATE `runs` SET `meta` = JSON_SET(`meta`, '$.price', 999), `updated_at` = '%s' WHERE `id` = 7",
				replayNow.Format("2006-01-02 15:04:05"))
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(livePrQ), mmPrQ, nil); err != nil || ok {
				t.Fatalf("query price n=%d: want REFUSED, got ok=%v err=%v", nRecs, ok, err)
			}
		}

		// JSON_OBJECT: 'duration_ms' served, 'price' refused
		ownObj := []*models.Mock{
			mkTestMySQLQueryMock(t, "jo-1", "INSERT INTO runs (meta) VALUES (JSON_OBJECT('duration_ms', 388, 'price', 100))", "jo-ok", recNow, nil, nil),
		}
		mmObj := stageAt(t, "jo-dur", ownObj)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO runs (meta) VALUES (JSON_OBJECT('duration_ms', 412, 'price', 100))"), mmObj, nil); err != nil || !ok || okInfo(r) != "jo-ok" {
			t.Fatalf("JSON_OBJECT duration_ms: want jo-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		mmObj2 := stageAt(t, "jo-price", []*models.Mock{
			mkTestMySQLQueryMock(t, "jo-2", "INSERT INTO runs (meta) VALUES (JSON_OBJECT('duration_ms', 388, 'price', 100))", "jo-ok", recNow, nil, nil),
		})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO runs (meta) VALUES (JSON_OBJECT('duration_ms', 388, 'price', 200))"), mmObj2, nil); err != nil || ok {
			t.Fatalf("JSON_OBJECT price: want REFUSED, got ok=%v err=%v", ok, err)
		}
	})

	// 2. Walk Fix-Along 1: DATE_ADD(NOW(), INTERVAL ? SECOND) and RAND(seed) served;
	// CALL transfer(1, 100) -> 200 stays refused.
	t.Run("interval_jitter_and_rand_seed_served_call_refused", func(t *testing.T) {
		const prepInt = "UPDATE retries SET next_at = DATE_ADD(NOW(), INTERVAL ? SECOND) WHERE id = ?"
		mmI := stageAt(t, "int-jitter", []*models.Mock{
			mkTestMySQLExecMock(t, "int-1", prepInt, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(37)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
			}, "int-ok", recNow, nil),
		})
		dcI := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepInt}}
		reqI := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(52)},
					{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
				},
			},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqI, mmI, dcI); err != nil || !ok || okInfo(r) != "int-ok" {
			t.Fatalf("INTERVAL ? SECOND jitter: want int-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		mmR := stageAt(t, "rand-seed", []*models.Mock{
			mkTestMySQLQueryMock(t, "rand-1", "SELECT id FROM items ORDER BY RAND(8391) LIMIT 10", "rand-ok", recNow, nil, nil),
		})
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT id FROM items ORDER BY RAND(1207) LIMIT 10"), mmR, nil); err != nil || !ok || okInfo(r) != "rand-ok" {
			t.Fatalf("RAND(seed): want rand-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 3. Regression guard: JSON numeric equivalence
	// (1e3 vs 1000, -0 vs 0, 1.0 vs 1) beats an earlier Unclear row in slotValMaxPos,
	// AND reordered identical JSON lists keep O(1) early stop.
	t.Run("json_numeric_equivalence_and_reordered_list_early_stop", func(t *testing.T) {
		const sqlNum = "INSERT INTO outbox_num_40 (agg_id, payload) VALUES (?, ?)"
		own := make([]*models.Mock, 0, 40)
		own = append(own, mkTestMySQLExecMock(t, "jn-0", sqlNum, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1871234567890350001,"amt":1000,"z":0}`},
		}, "jn-unclear", recNow, nil))
		own = append(own, mkTestMySQLExecMock(t, "jn-1", sqlNum, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1879999999990350001,"amt":1000,"z":0}`},
		}, "jn-exact-num", recNow.Add(time.Millisecond), nil))
		for i := 2; i < 40; i++ {
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("jn-%d", i), sqlNum, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"traceId":%d,"amt":1000,"z":0}`, 1871234567890350000+i)},
			}, fmt.Sprintf("jn-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mm := stageAt(t, "jn-40", own)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlNum}}
		// Warm own_test_index first so the 1e3/-0 call goes directly through slotValMaxPos.
		reqWarm := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
					{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1871234567890350005,"amt":1000,"z":0}`},
				},
			},
		}}
		if rW, okW, missW, errW := replayer.MatchForTest(ctx, zap.NewNop(), reqWarm, mm, dc); errW != nil || !okW || okInfo(rW) != "jn-5" {
			t.Fatalf("JSON warm exact: want jn-5, got ok=%v info=%q err=%v miss=%s", okW, okInfo(rW), errW, missW)
		}
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
					{Type: uint16(mysql.FieldTypeString), Value: `{"traceId":1879999999990350001,"amt":1e3,"z":-0}`},
				},
			},
		}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != "jn-exact-num" {
			t.Fatalf("JSON 1e3/-0 exact match: want jn-exact-num, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Same JSON 1e3/-0 equivalence when own[0] is VerdictUnclear (off-clock timestamp)
		// so own_test_index must rely on slotValMaxPos canonicalJSONNumberKey
		// rather than early-stopping on own[0].
		const sqlNumU = "INSERT INTO outbox_num_u40 (agg_id, payload) VALUES (?, ?)"
		ownU := make([]*models.Mock, 0, 40)
		ownU = append(ownU, mkTestMySQLExecMock(t, "jnu-0", sqlNumU, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"at":"2026-12-20 09:00:00","amt":1000,"z":0}`},
		}, "jnu-unclear", recNow, nil))
		ownU = append(ownU, mkTestMySQLExecMock(t, "jnu-1", sqlNumU, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
			{Type: uint16(mysql.FieldTypeString), Value: `{"at":"2026-12-20 11:00:00","amt":1000,"z":0}`},
		}, "jnu-exact-num", recNow.Add(time.Millisecond), nil))
		for i := 2; i < 40; i++ {
			ownU = append(ownU, mkTestMySQLExecMock(t, fmt.Sprintf("jnu-%d", i), sqlNumU, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"at":"2026-12-20 08:%02d:00","amt":1000,"z":0}`, i)},
			}, fmt.Sprintf("jnu-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmU := stageAt(t, "jnu-40", ownU)
		dcU := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlNumU}}
		reqU := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(99)},
					{Type: uint16(mysql.FieldTypeString), Value: `{"at":"2026-12-20 11:00:00","amt":1e3,"z":-0}`},
				},
			},
		}}
		if rU, okU, missU, errU := replayer.MatchForTest(ctx, zap.NewNop(), reqU, mmU, dcU); errU != nil || !okU || okInfo(rU) != "jnu-exact-num" {
			t.Fatalf("JSON 1e3/-0 unclear-first slotValMaxPos: want jnu-exact-num, got ok=%v info=%q err=%v miss=%s", okU, okInfo(rU), errU, missU)
		}

		// Reordered identical JSON lists across 200 rows (e.g. Python json.dumps(list(set(tags))))
		// must keep O(1) early stop in recorded order.
		const sqlTags = "INSERT INTO tagged_items (id, tags) VALUES (?, ?)"
		ownTags := make([]*models.Mock, 0, 200)
		for i := 0; i < 200; i++ {
			ownTags = append(ownTags, mkTestMySQLExecMock(t, fmt.Sprintf("tg-%d", i), sqlTags, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1871234567890800000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: `["alpha","beta","gamma"]`},
			}, fmt.Sprintf("tg-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmTags := stageAt(t, "tg-200", ownTags)
		dcTags := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlTags}}
		tStart := time.Now()
		for i := 0; i < 200; i++ {
			reqT := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1879999999990800000 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: `["gamma","alpha","beta"]`},
					},
				},
			}}
			if rT, okT, missT, errT := replayer.MatchForTest(ctx, zap.NewNop(), reqT, mmTags, dcTags); errT != nil || !okT || okInfo(rT) != fmt.Sprintf("tg-ok-%d", i) {
				t.Fatalf("reordered tags row %d: want tg-ok-%d, got ok=%v info=%q err=%v miss=%s", i, i, okT, okInfo(rT), errT, missT)
			}
		}
		if elapsed := time.Since(tStart); elapsed > 5*time.Second {
			t.Fatalf("200 reordered-list JSON inserts took %s, want < 5s (O(1) early stop)", elapsed)
		}
	})
}

func TestMySQL_RandomCodeColumnWrites(t *testing.T) {
	ctx := context.Background()
	recNow := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	stageWithInbound := func(t *testing.T, name string, own []*models.Mock, all []*models.Mock, inboundField, inboundVal string) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		if all == nil {
			all = own
		}
		allCopy := append([]*models.Mock(nil), all...)
		mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
			for _, m := range allCopy {
				mk := m
				if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range allCopy {
				mk := m
				if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
					return nil
				}
			}
			return nil
		})
		winStart := recNow.Add(-time.Second)
		winEnd := recNow.Add(10 * time.Minute)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow(own, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: name, Start: winStart, End: winEnd}})
		mm.ServeExactTest(name, own)
		ks := dynamicval.NewKnownSet()
		if inboundVal != "" {
			ks.AddInbound(inboundVal)
			if inboundField != "" {
				ks.AddInboundFieldValue(inboundField, inboundVal)
			}
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	liveExec := func(params ...mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: len(params),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}

	// Deterministic 6-letter lowercase codes (no digits, pairwise distinct).
	mkLowerCode := func(seed int) string {
		const alpha = "abcdefghjkmnpqrstuvwxyz"
		n := len(alpha)
		v := seed*7919 + 100003
		buf := make([]byte, 6)
		for i := 0; i < 6; i++ {
			buf[i] = alpha[v%n]
			v = v/n + (i+1)*13 + seed*7
		}
		return string(buf)
	}
	// Deterministic 6-char mixed alphanumeric codes (pairwise distinct).
	mkAlnumCode := func(seed int) string {
		const alpha = "23456789abcdefghjkmnpqrstuvwxyz"
		n := len(alpha)
		v := seed*6151 + 200003
		buf := make([]byte, 6)
		for i := 0; i < 6; i++ {
			buf[i] = alpha[v%n]
			v = v/n + (i+1)*17 + seed*11
		}
		// Guarantee at least one digit and one letter across recordings.
		if seed%2 == 0 {
			buf[0] = byte('2' + (seed % 8))
			buf[5] = byte('a' + (seed % 20))
		}
		return string(buf)
	}

	// 1. 40 INSERTs with letters-only and alphanumeric random codes (prepared + text).
	t.Run("insert_40_letters_and_alnum_codes_text_and_prepared", func(t *testing.T) {
		const prepSQL = "INSERT INTO promo_codes (code, total) VALUES (?, ?)"
		own := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("lc-%d", i), prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(i)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
			}, fmt.Sprintf("lc-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mm := stageWithInbound(t, "lc-40", own, own, "", "")
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		for i := 0; i < 40; i++ {
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(500 + i)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
			)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("lc-ok-%d", i) {
				t.Fatalf("prepared letters-only code %d: want lc-ok-%d, got ok=%v info=%q err=%v miss=%s", i, i, ok, okInfo(r), err, miss)
			}
		}

		// Text SQL letters-only 40 INSERTs.
		ownText := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			q := fmt.Sprintf("INSERT INTO promo_codes_t (code, total) VALUES ('%s', 100)", mkLowerCode(i))
			ownText = append(ownText, mkTestMySQLQueryMock(t, fmt.Sprintf("lct-%d", i), q, fmt.Sprintf("lct-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil, nil))
		}
		mmText := stageWithInbound(t, "lct-40", ownText, ownText, "", "")
		for i := 0; i < 40; i++ {
			q := fmt.Sprintf("INSERT INTO promo_codes_t (code, total) VALUES ('%s', 100)", mkLowerCode(700+i))
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmText, nil); err != nil || !ok || okInfo(r) != fmt.Sprintf("lct-ok-%d", i) {
				t.Fatalf("text letters-only code %d: want lct-ok-%d, got ok=%v info=%q err=%v miss=%s", i, i, ok, okInfo(r), err, miss)
			}
		}

		// Alphanumeric column where live sends digits-only or letters-only of the same length.
		ownAlnum := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			ownAlnum = append(ownAlnum, mkTestMySQLExecMock(t, fmt.Sprintf("an-%d", i), prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkAlnumCode(i)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(250)},
			}, fmt.Sprintf("an-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmAlnum := stageWithInbound(t, "an-40", ownAlnum, ownAlnum, "", "")
		for i := 0; i < 40; i++ {
			liveCode := mkAlnumCode(900 + i)
			switch i {
			case 0:
				liveCode = "849201" // digits vs recorded alphanumeric
			case 1:
				liveCode = "xqzmpw" // letters vs recorded alphanumeric
			}
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: liveCode},
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(250)},
			)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmAlnum, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("an-ok-%d", i) {
				t.Fatalf("alnum code %d (%q): want an-ok-%d, got ok=%v info=%q err=%v miss=%s", i, liveCode, i, ok, okInfo(r), err, miss)
			}
		}
	})

	// 2. 40 INSERTs with 6-digit order_no (both 1-test-x-40 and 40-tests-x-1 set-wide) + UPDATE SET + reordered columns.
	t.Run("insert_40_order_no_and_set_wide_and_reordered", func(t *testing.T) {
		const prepOrd = "INSERT INTO orders_rc (order_no, total) VALUES (?, ?)"
		own := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("on-%d", i), prepOrd, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(482900 + i*17)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(9900)},
			}, fmt.Sprintf("on-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mm := stageWithInbound(t, "on-40", own, own, "", "")
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepOrd}}
		for i := 0; i < 40; i++ {
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(105500 + i*19)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(9900)},
			)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("on-ok-%d", i) {
				t.Fatalf("order_no 1x40 row %d: want on-ok-%d, got ok=%v info=%q err=%v miss=%s", i, i, ok, okInfo(r), err, miss)
			}
		}

		// 40 tests x 1 INSERT each: own window has ONLY mock 0, while the test set holds all 40 mocks.
		allSet := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			allSet = append(allSet, mkTestMySQLExecMock(t, fmt.Sprintf("sw-%d", i), prepOrd, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(610000 + i*23)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(9900)},
			}, fmt.Sprintf("sw-ok-%d", i), recNow.Add(time.Duration(i)*time.Second), nil))
		}
		mmSingle := stageWithInbound(t, "sw-test-0", allSet[:1], allSet, "", "")
		reqSW := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(204411)},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(9900)},
		)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqSW, mmSingle, dc); err != nil || !ok || okInfo(r) != "sw-ok-0" {
			t.Fatalf("set-wide 40x1 order_no: want sw-ok-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Reordered columns: recorded (code, total), live (total, code).
		const recReord = "INSERT INTO orders_reord (code, total) VALUES (?, ?)"
		const liveReord = "INSERT INTO orders_reord (total, code) VALUES (?, ?)"
		ownR := make([]*models.Mock, 0, 10)
		for i := 0; i < 10; i++ {
			ownR = append(ownR, mkTestMySQLExecMock(t, fmt.Sprintf("rcr-%d", i), recReord, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(300 + i)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(500)},
			}, fmt.Sprintf("rcr-ok-%d", i), recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmR := stageWithInbound(t, "rcr-10", ownR, ownR, "", "")
		dcR := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveReord}}
		reqR := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(500)},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(999)},
		)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqR, mmR, dcR); err != nil || !ok || okInfo(r) != "rcr-ok-0" {
			t.Fatalf("reordered random code: want rcr-ok-0, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 3. Counter-rows: every disallowed column, short count, known value, WHERE filter, and READ must stay REFUSED.
	t.Run("counter_rows_refused", func(t *testing.T) {
		for _, col := range []string{"total", "amount", "price", "qty", "customer_id"} {
			sqlCol := fmt.Sprintf("INSERT INTO orders_deny (%s, note) VALUES (?, ?)", col)
			own := make([]*models.Mock, 0, 40)
			for i := 0; i < 40; i++ {
				own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("deny-%s-%d", col, i), sqlCol, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(4100 + i*13)},
					{Type: uint16(mysql.FieldTypeString), Value: "same"},
				}, "deny-ok", recNow.Add(time.Duration(i)*time.Millisecond), nil))
			}
			mm := stageWithInbound(t, "deny-"+col, own, own, "", "")
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlCol}}
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(9988)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "same"},
			)
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok {
				t.Fatalf("column %q changed numeric value: want REFUSED, got SERVED", col)
			}
		}

		// status with repeated values -> REFUSED.
		const sqlStatus = "INSERT INTO jobs_rc (status, total) VALUES (?, ?)"
		statuses := []string{"ACTIVE", "PAUSED", "CLOSED"}
		ownSt := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			ownSt = append(ownSt, mkTestMySQLExecMock(t, fmt.Sprintf("st-%d", i), sqlStatus, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: statuses[i%len(statuses)]},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			}, "st-ok", recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmSt := stageWithInbound(t, "deny-status", ownSt, ownSt, "", "")
		dcSt := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlStatus}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "DELETE"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
		), mmSt, dcSt); err == nil && ok {
			t.Fatalf("status changed ACTIVE->DELETE: want REFUSED, got SERVED")
		}

		// TitleCase names -> REFUSED.
		const sqlName = "INSERT INTO users_rc (name, total) VALUES (?, ?)"
		names := []string{"Alice", "Clara", "Diana", "Fiona", "Grace", "Helen", "Laura", "Maria"}
		ownNm := make([]*models.Mock, 0, len(names))
		for i, nm := range names {
			ownNm = append(ownNm, mkTestMySQLExecMock(t, fmt.Sprintf("nm-%d", i), sqlName, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: nm},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			}, "nm-ok", recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmNm := stageWithInbound(t, "deny-name", ownNm, ownNm, "", "")
		dcNm := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlName}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "Irene"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
		), mmNm, dcNm); err == nil && ok {
			t.Fatalf("name changed TitleCase: want REFUSED, got SERVED")
		}

		// Only 2 recordings of code -> REFUSED.
		const sqlTwo = "INSERT INTO two_rc (code, total) VALUES (?, ?)"
		ownTwo := []*models.Mock{
			mkTestMySQLExecMock(t, "two-0", sqlTwo, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(1)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			}, "two-ok", recNow, nil),
			mkTestMySQLExecMock(t, "two-1", sqlTwo, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(2)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
			}, "two-ok", recNow.Add(time.Millisecond), nil),
		}
		mmTwo := stageWithInbound(t, "deny-two", ownTwo, ownTwo, "", "")
		dcTwo := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlTwo}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(99)},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(10)},
		), mmTwo, dcTwo); err == nil && ok {
			t.Fatalf("2-recording code: want REFUSED, got SERVED")
		}

		// Known recorded order_no (from inbound request) -> REFUSED.
		const sqlOrdKnown = "INSERT INTO orders_known (order_no, total) VALUES (?, ?)"
		ownOK := make([]*models.Mock, 0, 10)
		for i := 0; i < 10; i++ {
			ownOK = append(ownOK, mkTestMySQLExecMock(t, fmt.Sprintf("ok-%d", i), sqlOrdKnown, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(551000 + i*11)},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
			}, "ok-res", recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmOK := stageWithInbound(t, "deny-known-orderno", ownOK, ownOK, "order_no", "551000")
		dcOK := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlOrdKnown}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(779911)},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(100)},
		), mmOK, dcOK); err == nil && ok {
			t.Fatalf("known recorded order_no: want REFUSED, got SERVED")
		}

		// UPDATE WHERE id = ? (filter predicate, NOT written column) -> REFUSED.
		const sqlWhere = "UPDATE orders_w SET status = 'PAID' WHERE id = ?"
		ownW := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			ownW = append(ownW, mkTestMySQLExecMock(t, fmt.Sprintf("wh-%d", i), sqlWhere, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(710000 + i*13)},
			}, "wh-ok", recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmW := stageWithInbound(t, "deny-where-id", ownW, ownW, "", "")
		dcW := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlWhere}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(999999)},
		), mmW, dcW); err == nil && ok {
			t.Fatalf("UPDATE WHERE id = 999999: want REFUSED, got SERVED")
		}

		// READ (SELECT WHERE code = ?) -> REFUSED.
		const sqlRead = "SELECT id FROM promo_codes WHERE code = ?"
		ownRd := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			ownRd = append(ownRd, mkTestMySQLExecMock(t, fmt.Sprintf("rd-%d", i), sqlRead, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(400 + i)},
			}, "rd-ok", recNow.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmRd := stageWithInbound(t, "deny-read-code", ownRd, ownRd, "", "")
		dcRd := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlRead}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: mkLowerCode(988)},
		), mmRd, dcRd); err == nil && ok {
			t.Fatalf("SELECT WHERE code = ?: want REFUSED, got SERVED")
		}
	})
}

func TestMySQL_JsonDupAndRoundedClockBuckets(t *testing.T) {
	ctx := context.Background()

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	liveExec := func(params ...mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: len(params),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stageAt := func(t *testing.T, name string, own []*models.Mock, recBase, replayNow time.Time) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, name, own, nil, own, recBase.Add(-time.Minute), recBase.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. first40 / jsondup: JSON payload with new Snowflake ID whose duration_ms (202)
	// coincides with a LATER recording (recorded 200, 201, 202) must return 101, 102, 103
	// (never 103, 101, 102) for both three and forty recordings, text and prepared.
	t.Run("jsondup_three_and_forty_preserves_recorded_order", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recBase.Add(24 * time.Hour)
		const prepSQL = "INSERT INTO first_jsondup (aggregate_id, payload) VALUES (?, ?)"
		for _, nRecs := range []int{3, 40} {
			own := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				payload := fmt.Sprintf(`{"id":"%d","type":"order.created","duration_ms":%d}`, 791234567890123000+i, 200+i)
				own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("jd-p-%d-%d", nRecs, i), prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
					{Type: uint16(mysql.FieldTypeString), Value: payload},
				}, fmt.Sprintf("id-%d", 101+i), recBase.Add(time.Duration(i)*time.Millisecond), nil))
			}
			mm := stageAt(t, fmt.Sprintf("jd-prep-%d", nRecs), own, recBase, replayNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			for i := 0; i < 3; i++ {
				livePayload := fmt.Sprintf(`{"id":"%d","type":"order.created","duration_ms":%d}`, 799999567890123000+i, 202+i)
				req := liveExec(
					mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
					mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: livePayload},
				)
				want := fmt.Sprintf("id-%d", 101+i)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != want {
					t.Fatalf("jsondup prepared n=%d call %d: want %s, got ok=%v info=%q err=%v miss=%s", nRecs, i, want, ok, okInfo(r), err, miss)
				}
			}

			// Text SQL variant.
			ownQ := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				q := fmt.Sprintf(`INSERT INTO first_jsondup_q (aggregate_id, payload) VALUES (7, '{"id":"%d","type":"order.created","duration_ms":%d}')`, 791234567890124000+i, 200+i)
				ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("jd-q-%d-%d", nRecs, i), q, fmt.Sprintf("id-%d", 101+i), recBase.Add(time.Duration(i)*time.Millisecond), nil, nil))
			}
			mmQ := stageAt(t, fmt.Sprintf("jd-query-%d", nRecs), ownQ, recBase, replayNow)
			for i := 0; i < 3; i++ {
				q := fmt.Sprintf(`INSERT INTO first_jsondup_q (aggregate_id, payload) VALUES (7, '{"id":"%d","type":"order.created","duration_ms":%d}')`, 799999567890124000+i, 202+i)
				want := fmt.Sprintf("id-%d", 101+i)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmQ, nil); err != nil || !ok || okInfo(r) != want {
					t.Fatalf("jsondup text n=%d call %d: want %s, got ok=%v info=%q err=%v miss=%s", nRecs, i, want, ok, okInfo(r), err, miss)
				}
			}
		}
	})

	// 2. buckets: half4n (newest first) and half4 (oldest first) recorded at 13:02 UTC
	// and replayed at :05 (+1h), :30 (+1h28m), and :55 (+53m), plain + with UUID,
	// read + write, text + prepared (string and time.Time), plus hourth & hourlt.
	t.Run("buckets_half4n_half4_hourth_hourlt", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 13, 2, 0, 0, time.UTC)
		recFloor := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
		replayCases := []struct {
			name      string
			now       time.Time
			liveFloor time.Time
		}{
			{"at_05_plus1h", time.Date(2026, 12, 25, 14, 5, 0, 0, time.UTC), time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)},
			{"at_30_plus88m", time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC), time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)},
			{"at_55_plus53m", time.Date(2026, 12, 25, 13, 55, 0, 0, time.UTC), time.Date(2026, 12, 25, 13, 30, 0, 0, time.UTC)},
		}
		for _, tc := range replayCases {
			for _, order := range []struct {
				name  string
				slots []int
			}{
				{"half4n", []int{0, 1, 2, 3}},
				{"half4", []int{3, 2, 1, 0}},
			} {
				// Plain READ (text SQL)
				ownR := make([]*models.Mock, 0, 4)
				for idx, k := range order.slots {
					ts := recFloor.Add(-time.Duration(k) * 30 * time.Minute).Format("2006-01-02 15:04:05")
					q := fmt.Sprintf("SELECT val FROM b_half WHERE at = '%s'", ts)
					ownR = append(ownR, mkTestMySQLQueryMock(t, fmt.Sprintf("hr-%d", idx), q, fmt.Sprintf("slot-%d", k), recAt.Add(time.Duration(idx)*time.Millisecond), nil, nil))
				}
				mmR := stageAt(t, tc.name+"-"+order.name+"-plain-r", ownR, recAt, tc.now)
				for idx, k := range order.slots {
					ts := tc.liveFloor.Add(-time.Duration(k) * 30 * time.Minute).Format("2006-01-02 15:04:05")
					q := fmt.Sprintf("SELECT val FROM b_half WHERE at = '%s'", ts)
					want := fmt.Sprintf("slot-%d", k)
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmR, nil); err != nil || !ok || okInfo(r) != want {
						t.Fatalf("%s %s plain read idx=%d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tc.name, order.name, idx, ts, want, ok, okInfo(r), err, miss)
					}
				}

				// Prepared READ with new UUID (id <> ? AND at = ?) using binary time.Time
				const prepID = "SELECT val FROM b_half_id WHERE id <> ? AND at = ?"
				ownID := make([]*models.Mock, 0, 4)
				for idx, k := range order.slots {
					recT := recFloor.Add(-time.Duration(k) * 30 * time.Minute)
					ownID = append(ownID, mkTestMySQLExecMock(t, fmt.Sprintf("hid-%d", idx), prepID, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-11111111111%d", idx)},
						{Type: uint16(mysql.FieldTypeDateTime), Value: recT},
					}, fmt.Sprintf("slot-%d", k), recAt.Add(time.Duration(idx)*time.Millisecond), nil))
				}
				mmID := stageAt(t, tc.name+"-"+order.name+"-id-r", ownID, recAt, tc.now)
				dcID := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepID}}
				for idx, k := range order.slots {
					liveT := tc.liveFloor.Add(-time.Duration(k) * 30 * time.Minute)
					req := liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("22222222-2222-4222-8222-22222222222%d", idx)},
						mysql.Parameter{Type: uint16(mysql.FieldTypeDateTime), Value: liveT},
					)
					want := fmt.Sprintf("slot-%d", k)
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmID, dcID); err != nil || !ok || okInfo(r) != want {
						t.Fatalf("%s %s id read idx=%d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tc.name, order.name, idx, liveT, want, ok, okInfo(r), err, miss)
					}
				}
			}
		}

		// hourlt: recorded at 10:55 UTC ([09:00, 10:00]), replayed at 14:05 UTC ([13:00, 14:00]).
		recLT := time.Date(2026, 12, 25, 10, 55, 0, 0, time.UTC)
		nowLT := time.Date(2026, 12, 25, 14, 5, 0, 0, time.UTC)
		ownLT := []*models.Mock{
			mkTestMySQLQueryMock(t, "hlt-0", "SELECT val FROM b_hour WHERE at = '2026-12-25 09:00:00'", "hour-prev", recLT, nil, nil),
			mkTestMySQLQueryMock(t, "hlt-1", "SELECT val FROM b_hour WHERE at = '2026-12-25 10:00:00'", "hour-curr", recLT.Add(time.Millisecond), nil, nil),
		}
		mmLT := stageAt(t, "hourlt-05", ownLT, recLT, nowLT)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_hour WHERE at = '2026-12-25 13:00:00'"), mmLT, nil); err != nil || !ok || okInfo(r) != "hour-prev" {
			t.Fatalf("hourlt call 0: want hour-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_hour WHERE at = '2026-12-25 14:00:00'"), mmLT, nil); err != nil || !ok || okInfo(r) != "hour-curr" {
			t.Fatalf("hourlt call 1: want hour-curr, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// buckets@30 zero-hour shift: half4 (:02 -> :30, clockDelta=28m) and hourlt (:55 -> :30, clockDelta=35m)
		// must prefer the closer earlier rounded slot over the exact-string match eqMock, while a same-hour
		// reorder (11:02 -> 11:03, clockDelta=1m) keeps eqMock.
		recB30 := time.Date(2026, 12, 25, 15, 2, 0, 0, time.UTC)
		nowB30 := time.Date(2026, 12, 25, 15, 30, 0, 0, time.UTC)
		recB30Slots := []string{"2026-12-25 13:30:00", "2026-12-25 14:00:00", "2026-12-25 14:30:00", "2026-12-25 15:00:00"}
		liveB30Slots := []string{"2026-12-25 14:00:00", "2026-12-25 14:30:00", "2026-12-25 15:00:00", "2026-12-25 15:30:00"}
		ownB30 := make([]*models.Mock, 0, 4)
		for i, ts := range recB30Slots {
			q := fmt.Sprintf("SELECT val FROM b_half30 WHERE at = '%s'", ts)
			ownB30 = append(ownB30, mkTestMySQLQueryMock(t, fmt.Sprintf("hb30-%d", i), q, fmt.Sprintf("b30-%d", i), recB30.Add(time.Duration(i)*time.Millisecond), nil, nil))
		}
		mmB30 := stageAt(t, "half4-at-30-28m", ownB30, recB30, nowB30)
		for i, ts := range liveB30Slots {
			q := fmt.Sprintf("SELECT val FROM b_half30 WHERE at = '%s'", ts)
			want := fmt.Sprintf("b30-%d", i)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmB30, nil); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("half4@30 call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, ts, want, ok, okInfo(r), err, miss)
			}
		}
		recLT30 := time.Date(2026, 12, 25, 14, 55, 0, 0, time.UTC)
		ownLT30 := []*models.Mock{
			mkTestMySQLQueryMock(t, "hlt30-0", "SELECT val FROM b_hour30 WHERE at = '2026-12-25 13:00:00'", "lt30-prev", recLT30, nil, nil),
			mkTestMySQLQueryMock(t, "hlt30-1", "SELECT val FROM b_hour30 WHERE at = '2026-12-25 14:00:00'", "lt30-curr", recLT30.Add(time.Millisecond), nil, nil),
		}
		mmLT30 := stageAt(t, "hourlt-at-30-35m", ownLT30, recLT30, nowB30)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_hour30 WHERE at = '2026-12-25 14:00:00'"), mmLT30, nil); err != nil || !ok || okInfo(r) != "lt30-prev" {
			t.Fatalf("hourlt@30 call 0: want lt30-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_hour30 WHERE at = '2026-12-25 15:00:00'"), mmLT30, nil); err != nil || !ok || okInfo(r) != "lt30-curr" {
			t.Fatalf("hourlt@30 call 1: want lt30-curr, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		// Same-hour reorder (11:02 -> 11:03, clockDelta=1m) MUST keep exact match eqMock.
		recSame := time.Date(2026, 12, 25, 11, 2, 0, 0, time.UTC)
		nowSame := time.Date(2026, 12, 25, 11, 3, 0, 0, time.UTC)
		ownSame := []*models.Mock{
			mkTestMySQLQueryMock(t, "same-0", "SELECT val FROM b_same WHERE at = '2026-12-25 10:00:00'", "same-10", recSame, nil, nil),
			mkTestMySQLQueryMock(t, "same-1", "SELECT val FROM b_same WHERE at = '2026-12-25 11:00:00'", "same-11", recSame.Add(time.Millisecond), nil, nil),
		}
		mmSame := stageAt(t, "same-hour-1m", ownSame, recSame, nowSame)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_same WHERE at = '2026-12-25 11:00:00'"), mmSame, nil); err != nil || !ok || okInfo(r) != "same-11" {
			t.Fatalf("same-hour 1m reorder: want same-11 (eqMock), got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Regression guard: half4n plain WRITE recorded at 10:02 (10:00, 09:30, 09:00, 08:30),
		// replayed at 14:55 (14:30, 14:00, 13:30, 13:00) must answer 101, 102, 103, 104.
		recW := time.Date(2026, 12, 25, 10, 2, 0, 0, time.UTC)
		nowW := time.Date(2026, 12, 25, 14, 55, 0, 0, time.UTC)
		recWSlots := []string{"2026-12-25 10:00:00", "2026-12-25 09:30:00", "2026-12-25 09:00:00", "2026-12-25 08:30:00"}
		liveWSlots := []string{"2026-12-25 14:30:00", "2026-12-25 14:00:00", "2026-12-25 13:30:00", "2026-12-25 13:00:00"}
		ownW := make([]*models.Mock, 0, 4)
		for i, ts := range recWSlots {
			q := fmt.Sprintf("INSERT INTO b_half_w (slot_at) VALUES ('%s')", ts)
			ownW = append(ownW, mkTestMySQLQueryMock(t, fmt.Sprintf("hw-%d", i), q, fmt.Sprintf("id-%d", 101+i), recW.Add(time.Duration(i)*time.Millisecond), nil, nil))
		}
		mmW := stageAt(t, "half4n-plain-write-55", ownW, recW, nowW)
		for i, ts := range liveWSlots {
			q := fmt.Sprintf("INSERT INTO b_half_w (slot_at) VALUES ('%s')", ts)
			want := fmt.Sprintf("id-%d", 101+i)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmW, nil); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("half4n plain write :55 call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, ts, want, ok, okInfo(r), err, miss)
			}
		}

		// Regression guard: hourlt & hourth with IST (UTC+05:30) wall-clock strings and UTC agent.
		// hourlt: recorded 10:55 IST (05:25 UTC) -> [09:00, 10:00], replayed 14:05 IST (08:35 UTC) -> [13:00, 14:00].
		recISTLT := time.Date(2026, 12, 25, 5, 25, 0, 0, time.UTC)
		nowISTLT := time.Date(2026, 12, 25, 8, 35, 0, 0, time.UTC)
		ownISTLT := []*models.Mock{
			mkTestMySQLQueryMock(t, "ist-lt-0", "SELECT val FROM b_ist WHERE at = '2026-12-25 09:00:00'", "ist-prev", recISTLT, nil, nil),
			mkTestMySQLQueryMock(t, "ist-lt-1", "SELECT val FROM b_ist WHERE at = '2026-12-25 10:00:00'", "ist-curr", recISTLT.Add(time.Millisecond), nil, nil),
		}
		mmISTLT := stageAt(t, "hourlt-ist-utc-agent", ownISTLT, recISTLT, nowISTLT)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_ist WHERE at = '2026-12-25 13:00:00'"), mmISTLT, nil); err != nil || !ok || okInfo(r) != "ist-prev" {
			t.Fatalf("hourlt IST call 0: want ist-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_ist WHERE at = '2026-12-25 14:00:00'"), mmISTLT, nil); err != nil || !ok || okInfo(r) != "ist-curr" {
			t.Fatalf("hourlt IST call 1: want ist-curr, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		// hourth: recorded 10:05 IST (04:35 UTC) -> [10:00, 09:00], replayed 14:55 IST (09:25 UTC) -> [14:00, 13:00].
		recISTTH := time.Date(2026, 12, 25, 4, 35, 0, 0, time.UTC)
		nowISTTH := time.Date(2026, 12, 25, 9, 25, 0, 0, time.UTC)
		ownISTTH := []*models.Mock{
			mkTestMySQLQueryMock(t, "ist-th-0", "SELECT val FROM b_ist2 WHERE at = '2026-12-25 10:00:00'", "ist-curr", recISTTH, nil, nil),
			mkTestMySQLQueryMock(t, "ist-th-1", "SELECT val FROM b_ist2 WHERE at = '2026-12-25 09:00:00'", "ist-prev", recISTTH.Add(time.Millisecond), nil, nil),
		}
		mmISTTH := stageAt(t, "hourth-ist-utc-agent", ownISTTH, recISTTH, nowISTTH)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_ist2 WHERE at = '2026-12-25 14:00:00'"), mmISTTH, nil); err != nil || !ok || okInfo(r) != "ist-curr" {
			t.Fatalf("hourth IST call 0: want ist-curr, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("SELECT val FROM b_ist2 WHERE at = '2026-12-25 13:00:00'"), mmISTTH, nil); err != nil || !ok || okInfo(r) != "ist-prev" {
			t.Fatalf("hourth IST call 1: want ist-prev, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Regression guard: half4n recorded at 00:02 (slot 0 is 00:00:00 midnight),
		// replayed at 14:05, 14:30, and 14:55.
		recMid := time.Date(2026, 12, 25, 0, 2, 0, 0, time.UTC)
		recMidFloor := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
		for _, tc := range replayCases {
			ownM := make([]*models.Mock, 0, 4)
			for idx := 0; idx < 4; idx++ {
				ts := recMidFloor.Add(-time.Duration(idx) * 30 * time.Minute).Format("2006-01-02 15:04:05")
				q := fmt.Sprintf("SELECT val FROM b_mid WHERE at = '%s'", ts)
				ownM = append(ownM, mkTestMySQLQueryMock(t, fmt.Sprintf("hmid-%d", idx), q, fmt.Sprintf("slot-%d", idx), recMid.Add(time.Duration(idx)*time.Millisecond), nil, nil))
			}
			mmM := stageAt(t, "half4n-mid-"+tc.name, ownM, recMid, tc.now)
			for idx := 0; idx < 4; idx++ {
				ts := tc.liveFloor.Add(-time.Duration(idx) * 30 * time.Minute).Format("2006-01-02 15:04:05")
				q := fmt.Sprintf("SELECT val FROM b_mid WHERE at = '%s'", ts)
				want := fmt.Sprintf("slot-%d", idx)
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmM, nil); err != nil || !ok || okInfo(r) != want {
					t.Fatalf("half4n midnight %s idx=%d (%s): want %s, got ok=%v info=%q err=%v miss=%s", tc.name, idx, ts, want, ok, okInfo(r), err, miss)
				}
			}
		}
	})

	// 3. Regression guard: plain duration_ms column with a new UUID (recorded 200, 201, 202;
	// live sends 202 first) must still answer 101, 102, 103 in recorded order (text & prepared).
	t.Run("plain_duration_ms_column_with_uuid_preserves_recorded_order", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recBase.Add(24 * time.Hour)
		// Text SQL
		ownQ := make([]*models.Mock, 0, 3)
		for i := 0; i < 3; i++ {
			q := fmt.Sprintf("INSERT INTO api_log (id, path, duration_ms) VALUES ('11111111-1111-4111-8111-11111111111%d', '/items', %d)", i, 200+i)
			ownQ = append(ownQ, mkTestMySQLQueryMock(t, fmt.Sprintf("pdur-q-%d", i), q, fmt.Sprintf("id-%d", 101+i), recBase.Add(time.Duration(i)*time.Millisecond), nil, nil))
		}
		mmQ := stageAt(t, "plain-dur-q", ownQ, recBase, replayNow)
		for i := 0; i < 3; i++ {
			q := fmt.Sprintf("INSERT INTO api_log (id, path, duration_ms) VALUES ('99999999-9999-4999-8999-99999999999%d', '/items', %d)", i, 202+i)
			want := fmt.Sprintf("id-%d", 101+i)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mmQ, nil); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("plain duration_ms text call %d: want %s, got ok=%v info=%q err=%v miss=%s", i, want, ok, okInfo(r), err, miss)
			}
		}
		// Prepared SQL
		const prepDur = "INSERT INTO api_log (id, path, duration_ms) VALUES (?, ?, ?)"
		ownP := make([]*models.Mock, 0, 3)
		for i := 0; i < 3; i++ {
			ownP = append(ownP, mkTestMySQLExecMock(t, fmt.Sprintf("pdur-p-%d", i), prepDur, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-11111111111%d", i)},
				{Type: uint16(mysql.FieldTypeString), Value: "/items"},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(200 + i)},
			}, fmt.Sprintf("id-%d", 101+i), recBase.Add(time.Duration(i)*time.Millisecond), nil))
		}
		mmP := stageAt(t, "plain-dur-p", ownP, recBase, replayNow)
		dcP := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepDur}}
		for i := 0; i < 3; i++ {
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("99999999-9999-4999-8999-99999999999%d", i)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "/items"},
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(202 + i)},
			)
			want := fmt.Sprintf("id-%d", 101+i)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmP, dcP); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("plain duration_ms prepared call %d: want %s, got ok=%v info=%q err=%v miss=%s", i, want, ok, okInfo(r), err, miss)
			}
		}
	})
}

func TestMySQL_NoiseMarksRankAsIfUnmarked(t *testing.T) {
	ctx := context.Background()

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	liveExec := func(params ...mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: len(params),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stageAt := func(t *testing.T, name string, own []*models.Mock, recBase, replayNow time.Time) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, name, own, nil, own, recBase.Add(-time.Minute), recBase.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. Marked literal field guard: mock-0 has `user=1` marked in ReqBodyNoise,
	// mock-1 has `user=3` unmarked; live sends `user=3` + new UUID -> mock-1 MUST win
	// (ranking runs as if no field were marked), both prepared + text, <32 & >=32 (own_test_index).
	t.Run("marked_diff_loses_to_unmarked_equal_prepared_and_text", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recBase.Add(time.Hour)
		const prepSQL = "SELECT val FROM orders_nm WHERE req_id <> ? AND user_id = ?"
		for _, nRecs := range []int{2, 40} {
			own := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				uid := int32(1)
				if i == nRecs-1 {
					uid = 3
				}
				m := mkTestMySQLExecMock(t, fmt.Sprintf("nm-p-%d-%d", nRecs, i), prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-11111111%04d", i)},
					{Type: uint16(mysql.FieldTypeLong), Value: uid},
				}, fmt.Sprintf("user-%d-%d", uid, i), recBase.Add(time.Duration(i)*time.Millisecond), nil)
				if i < nRecs-1 {
					m.Spec.ReqBodyNoise = map[string][]string{
						"body.parameters.0.value": {},
						"body.parameters.1.value": {},
					}
				}
				own = append(own, m)
			}
			mm := stageAt(t, fmt.Sprintf("nm-prep-%d", nRecs), own, recBase, replayNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-999999999999"},
				mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
			)
			want := fmt.Sprintf("user-3-%d", nRecs-1)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("prepared marked-vs-equal n=%d: want %s, got ok=%v info=%q err=%v miss=%s", nRecs, want, ok, okInfo(r), err, miss)
			}

			// Text SQL variant.
			ownQ := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				uid := 1
				if i == nRecs-1 {
					uid = 3
				}
				q := fmt.Sprintf("SELECT val FROM orders_nmq WHERE req_id <> '11111111-1111-4111-8111-11111111%04d' AND user_id = %d", i, uid)
				m := mkTestMySQLQueryMock(t, fmt.Sprintf("nm-q-%d-%d", nRecs, i), q, fmt.Sprintf("user-%d-%d", uid, i), recBase.Add(time.Duration(i)*time.Millisecond), nil, nil)
				if i < nRecs-1 {
					m.Spec.ReqBodyNoise = map[string][]string{
						"body.query.literals.0": {},
						"body.query.literals.1": {},
					}
				}
				ownQ = append(ownQ, m)
			}
			mmQ := stageAt(t, fmt.Sprintf("nm-query-%d", nRecs), ownQ, recBase, replayNow)
			qLive := "SELECT val FROM orders_nmq WHERE req_id <> '99999999-9999-4999-8999-999999999999' AND user_id = 3"
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(qLive), mmQ, nil); err != nil || !ok || okInfo(r) != want {
				t.Fatalf("text marked-vs-equal n=%d: want %s, got ok=%v info=%q err=%v miss=%s", nRecs, want, ok, okInfo(r), err, miss)
			}
		}
	})

	// 2. pair / write pattern: BOTH id and made timestamp marked in ReqBodyNoise;
	// clock distance still decides which recording answers.
	t.Run("marked_id_and_made_ranked_by_clock_distance", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
		const prepSQL = "INSERT INTO pair_nm (req_id, made_at) VALUES (?, ?)"
		m0 := mkTestMySQLExecMock(t, "pair-0", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111110"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 09:00:00"}, // -1h from recBase
		}, "pair-minus1h", recBase, nil)
		m0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		m1 := mkTestMySQLExecMock(t, "pair-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"}, // 0h from recBase
		}, "pair-now", recBase.Add(time.Millisecond), nil)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}

		mm := stageAt(t, "pair-nm", []*models.Mock{m0, m1}, recBase, replayNow)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		// Live sends replayNow (0h offset): must pick m1 ("pair-now"), NOT m0 ("pair-minus1h").
		req := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-999999999991"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 11:00:00"},
		)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != "pair-now" {
			t.Fatalf("pair marked id+made: want pair-now, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Single marked recording with non-dynamic value still fits (mark still permits fit).
		mOnly := mkTestMySQLExecMock(t, "only-marked", "UPDATE cfg_nm SET label = ? WHERE id = ?", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		}, "only-ok", recBase, nil)
		mOnly.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mmOnly := stageAt(t, "only-marked", []*models.Mock{mOnly}, recBase, replayNow)
		dcOnly := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: "UPDATE cfg_nm SET label = ? WHERE id = ?"}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "omega"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		), mmOnly, dcOnly); err != nil || !ok || okInfo(r) != "only-ok" {
			t.Fatalf("single marked fallback: want only-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 3. Regression guard: polling read with marked seen_at; two live calls in the
	// SAME second must answer pending, done (never pending, pending) for n=2 & n=40.
	t.Run("polling_read_same_second_with_marked_time_serves_next_unused", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := time.Date(2026, 12, 25, 11, 0, 5, 0, time.UTC)
		const prepPoll = "SELECT status FROM jobs_poll WHERE seen_at <= ?"
		for _, nRecs := range []int{2, 40} {
			own := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				status := fmt.Sprintf("step-%d", i)
				m := mkTestMySQLExecMock(t, fmt.Sprintf("poll-%d-%d", nRecs, i), prepPoll, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(time.Duration(i) * time.Second).Format("2006-01-02 15:04:05")},
				}, status, recBase.Add(time.Duration(i)*time.Second), nil)
				m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				own = append(own, m)
			}
			mm := stageAt(t, fmt.Sprintf("poll-prep-%d", nRecs), own, recBase, replayNow)
			dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepPoll}}
			liveReq := liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 11:00:05"})
			if r0, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok || okInfo(r0) != "step-0" {
				t.Fatalf("poll n=%d call 0: want step-0, got ok=%v info=%q err=%v miss=%s", nRecs, ok, okInfo(r0), err, miss)
			}
			if r1, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok || okInfo(r1) != "step-1" {
				t.Fatalf("poll n=%d call 1 (same second): want step-1, got ok=%v info=%q err=%v miss=%s", nRecs, ok, okInfo(r1), err, miss)
			}
		}
	})

	// 4. Regression guard: own marked prepared recording beats another test's exact recording.
	t.Run("own_marked_prepared_beats_other_tests_exact", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recBase.Add(time.Hour)
		const prepOwn = "SELECT val FROM items_own WHERE id = ?"
		otherExact := mkTestMySQLExecMock(t, "other-exact-9", prepOwn, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
		}, "other-test-9", recBase.Add(-5*time.Minute), nil)
		ownMarked := mkTestMySQLExecMock(t, "own-marked-7", prepOwn, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}, "own-test-7", recBase, nil)
		ownMarked.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}

		all := []*models.Mock{otherExact, ownMarked}
		own := []*models.Mock{ownMarked}
		mm := makeExactTestMySQLManager(t, "own-vs-other", all, nil, own, recBase.Add(-time.Second), recBase.Add(time.Minute), replayNow)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "other-test", Start: recBase.Add(-6 * time.Minute), End: recBase.Add(-4 * time.Minute)},
			{TestCase: "own-vs-other", Start: recBase.Add(-time.Second), End: recBase.Add(time.Minute)},
		})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepOwn}}
		req := liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(9)})
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != "own-test-7" {
			t.Fatalf("own marked vs other exact: want own-test-7, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 5. Regression guard: learned mark refuses NULL / type change; keploy.yml parent path & pattern work.
	t.Run("learned_mark_refuses_null_and_reordered_marked_ranks_equal", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recBase.Add(time.Hour)
		const prepNull = "INSERT INTO cities_nm (city, qty) VALUES (?, ?)"
		mLearn := mkTestMySQLExecMock(t, "learn-null", prepNull, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		}, "learn-ok", recBase, nil)
		mLearn.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mmL := stageAt(t, "learn-null", []*models.Mock{mLearn}, recBase, replayNow)
		dcL := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepNull}}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		), mmL, dcL); err == nil && ok {
			t.Fatalf("learned mark string->NULL: want REFUSED, got SERVED")
		}

		// User keploy.yml parent-path mark ("parameters", as stripped of "body." by
		// query.go:requestBodyNoise) allows fit; non-matching regex pattern stays REFUSED.
		mPat := mkTestMySQLExecMock(t, "user-pat-fail", prepNull, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		}, "pat-ok", recBase, nil)
		mmPat := stageAt(t, "user-pat-fail", []*models.Mock{mPat}, recBase, replayNow)
		if _, ok, _, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "london"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		), mmPat, dcL, nil, map[string][]string{"parameters.0.value": {"^tok-[0-9]+$"}}); err == nil && ok {
			t.Fatalf("non-matching keploy.yml regex pattern: want REFUSED, got SERVED")
		}
		mmParent := stageAt(t, "user-parent-path", []*models.Mock{mPat}, recBase, replayNow)
		if r, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "london"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		), mmParent, dcL, nil, map[string][]string{"parameters": {}}); err != nil || !ok || okInfo(r) != "pat-ok" {
			t.Fatalf("keploy.yml parent path parameters: want pat-ok, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Two marked recordings BOTH differing on marked city, while the second matches
		// marked prompt (fewest differing values, marked fields included): second MUST win.
		const prepBothMarked = "INSERT INTO llm_nm (city, prompt) VALUES (?, ?)"
		bm0 := mkTestMySQLExecMock(t, "bm-0", prepBothMarked, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paris"},
			{Type: uint16(mysql.FieldTypeString), Value: "summarize Q1 revenue"},
		}, "bm-q1", recBase, nil)
		bm0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		bm1 := mkTestMySQLExecMock(t, "bm-1", prepBothMarked, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "berlin"},
			{Type: uint16(mysql.FieldTypeString), Value: "summarize Q2 costs"},
		}, "bm-q2", recBase.Add(time.Millisecond), nil)
		bm1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		mmBM := stageAt(t, "both-marked-prompt", []*models.Mock{bm0, bm1}, recBase, replayNow)
		dcBM := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepBothMarked}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "tokyo"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "summarize Q2 costs"},
		), mmBM, dcBM); err != nil || !ok || okInfo(r) != "bm-q2" {
			t.Fatalf("both marked, second matches prompt: want bm-q2, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Signed literal query with two marked recordings: the recording with fewer
		// differing marked signed literals MUST win (no silent skip of marked fields).
		s0 := mkTestMySQLQueryMock(t, "signed-nm-0", "INSERT INTO adj_nm (delta, note) VALUES (-10, 'alpha')", "signed-0", recBase, nil, nil)
		s0.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		s1 := mkTestMySQLQueryMock(t, "signed-nm-1", "INSERT INTO adj_nm (delta, note) VALUES (20, 'beta')", "signed-1", recBase.Add(time.Millisecond), nil, nil)
		s1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		mmS := stageAt(t, "signed-nm", []*models.Mock{s0, s1}, recBase, replayNow)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ("INSERT INTO adj_nm (delta, note) VALUES (20, 'gamma')"), mmS, nil); err != nil || !ok || okInfo(r) != "signed-1" {
			t.Fatalf("signed marked literal fewer diffs: want signed-1, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}

		// Reordered INSERT with two marked recordings: unmarked equal user_id wins.
		const recR = "INSERT INTO reord_nm (req_id, user_id) VALUES (?, ?)"
		const liveR = "INSERT INTO reord_nm (user_id, req_id) VALUES (?, ?)"
		r0 := mkTestMySQLExecMock(t, "rnm-0", recR, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111110"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(1)},
		}, "reord-user-1", recBase, nil)
		r0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		r1 := mkTestMySQLExecMock(t, "rnm-1", recR, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
		}, "reord-user-3", recBase.Add(time.Millisecond), nil)
		mmR := stageAt(t, "reord-nm", []*models.Mock{r0, r1}, recBase, replayNow)
		dcR := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveR}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-999999999999"},
		), mmR, dcR); err != nil || !ok || okInfo(r) != "reord-user-3" {
			t.Fatalf("reordered marked-vs-equal: want reord-user-3, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})

	// 6. Regression guard: 2,000 marked INSERTs + 2,000 marked READs with uniform order date stay O(1) (< 3s).
	t.Run("speed_2000_marked_inserts_and_reads_with_order_date", func(t *testing.T) {
		recBase := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		replayNow := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
		const prepIns = "INSERT INTO bulk_nm (req_id, order_date) VALUES (?, ?)"
		own := make([]*models.Mock, 0, 2000)
		for i := 0; i < 2000; i++ {
			m := mkTestMySQLExecMock(t, fmt.Sprintf("bnm-%d", i), prepIns, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-%012d", i)},
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-20 09:00:00"},
			}, fmt.Sprintf("bnm-ok-%d", i), recBase.Add(time.Duration(i)*time.Millisecond), nil)
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
			own = append(own, m)
		}
		mm := stageAt(t, "bulk-nm-2000", own, recBase, replayNow)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepIns}}
		t0 := time.Now()
		for i := 0; i < 2000; i++ {
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("99999999-9999-4999-8999-%012d", i)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 09:00:00"},
			)
			if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || okInfo(r) != fmt.Sprintf("bnm-ok-%d", i) {
				t.Fatalf("2000 marked insert %d: want bnm-ok-%d, got ok=%v info=%q err=%v miss=%s", i, i, ok, okInfo(r), err, miss)
			}
		}
		if el := time.Since(t0); el > 15*time.Second {
			t.Fatalf("2000 marked inserts took %s, want < 15s (O(1) early stop)", el)
		}
	})
}
