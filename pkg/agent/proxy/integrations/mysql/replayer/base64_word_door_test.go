package replayer_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQLBase64WordDualReading_2(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 7, 43, 17, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	const smsSQL = "INSERT INTO sms (customer, channel, region) VALUES (?, ?, ?)"
	mkSMSMock := func(name, cust, chanVal, region string, lastID uint64, at time.Time) *models.Mock {
		m := mkTestMySQLExecMock(t, name, smsSQL, []mysql.Parameter{
			{Type: 0xfe, Value: cust},
			{Type: 0xfe, Value: chanVal},
			{Type: 0xfe, Value: region},
		}, "", at, nil)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "2"
		m.Spec.MySQLResponses = []mysql.Response{{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9, SequenceID: 1}, Type: "OK"},
				Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: 1, LastInsertID: lastID, StatusFlags: 2},
			},
		}}
		return m
	}
	smsDCtx := func() *wire.DecodeContext {
		return &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{7: smsSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 3}},
		}
	}

	// B1 end-to-end door regressions through replayer.MatchForTest: real wire
	// base64-encoded UTF-8 changes MUST be refused without marks.
	b1DoorCases := []struct {
		name     string
		recWord  string
		liveWord string
	}{
		{"4char_cjk_zhang_vs_li", enc("\u5f20"), enc("\u674e")},
		{"currency_eur_100_vs_200", enc("\u20ac100"), enc("\u20ac200")},
		{"mixed_hangul_latin", enc("\uc11c\uc6b8abc"), enc("\ubd80\uc0b0abc")},
		{"single_case_upper_han", "5L2A5L2A", "5L2B5L2B"},
	}
	for _, tc := range b1DoorCases {
		t.Run("b1_door_refuse_"+tc.name, func(t *testing.T) {
			m := mkSMSMock("m-"+tc.name, "session::1005", "card", tc.recWord, 5100, base.Add(time.Second))
			mm := makeExactTestMySQLManager(t, "tc-"+tc.name, []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
			liveReq := liveExecReq(7, []mysql.Parameter{
				{Type: 0xfe, Value: "session::1005"},
				{Type: 0xfe, Value: "card"},
				{Type: 0xfe, Value: tc.liveWord},
			})
			_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, smsDCtx())
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("%s (%q -> %q): MUST be REFUSED through MatchForTest, got SERVED", tc.name, tc.recWord, tc.liveWord)
			}
		})
	}

	// B3 end-to-end door regression: 70 KiB base64 JSON (>64 KiB, <=1 MiB)
	// must match its raw UTF-8 JSON counterpart and refuse plain text.
	t.Run("b3_door_70kib_base64_json_equal_and_refuse_plain", func(t *testing.T) {
		const sql = "SELECT id FROM docs WHERE payload = ?"
		pad := strings.Repeat("a", 54*1024)
		rawJSON := `{"city":"M` + "\u00fc" + `nchen","pad":"` + pad + `"}`
		b64 := enc(rawJSON)
		dctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{9: sql},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{9: {StatementID: 9, NumParams: 1}},
		}
		mEq := mkTestMySQLExecMock(t, "m-70k-eq", sql, []mysql.Parameter{{Type: 0xfe, Value: b64}}, "doc-ok", base.Add(time.Second), nil)
		mEq.Spec.Metadata["database"] = "shop"
		mmEq := makeExactTestMySQLManager(t, "tc-70k-eq", []*models.Mock{mEq}, nil, []*models.Mock{mEq}, winStart, winEnd, base.Add(time.Minute))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(9, []mysql.Parameter{{Type: 0xfe, Value: rawJSON}}), mmEq, dctx)
		if err != nil || !ok || okInfo(resp) != "doc-ok" {
			t.Fatalf("70KiB base64 JSON vs raw UTF-8 JSON must serve doc-ok, got ok=%v info=%q miss=%s err=%v", ok, okInfo(resp), miss, err)
		}

		mRef := mkTestMySQLExecMock(t, "m-70k-ref", sql, []mysql.Parameter{{Type: 0xfe, Value: b64}}, "doc-ok", base.Add(time.Second), nil)
		mRef.Spec.Metadata["database"] = "shop"
		mmRef := makeExactTestMySQLManager(t, "tc-70k-ref", []*models.Mock{mRef}, nil, []*models.Mock{mRef}, winStart, winEnd, base.Add(time.Minute))
		if _, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(9, []mysql.Parameter{{Type: 0xfe, Value: "plain_text"}}), mmRef, dctx); err2 != nil || ok2 {
			t.Fatalf("70KiB base64 JSON vs plain_text must be refused, got ok=%v err=%v", ok2, err2)
		}
	})

	// 200-caller concurrent -race check through replayer.MatchForTest.
	t.Run("concurrent_200_callers_match_for_test_race", func(t *testing.T) {
		const callers = 200
		mocks := make([]*models.Mock, 0, callers)
		for i := 0; i < callers; i++ {
			mocks = append(mocks, mkSMSMock(fmt.Sprintf("m-conc-%d", i), fmt.Sprintf("session::%d", i), "card", "zado", uint64(6000+i), base.Add(time.Duration(i+1)*time.Millisecond)))
		}
		mm := makeExactTestMySQLManager(t, "tc-conc-200", mocks, nil, mocks, winStart, winEnd, base.Add(time.Minute))
		var wg sync.WaitGroup
		errCh := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				liveReq := liveExecReq(7, []mysql.Parameter{
					{Type: 0xfe, Value: fmt.Sprintf("session::%d", id)},
					{Type: 0xfe, Value: "card"},
					{Type: 0xfe, Value: "shipped"},
				})
				_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, smsDCtx())
				if err != nil {
					errCh <- fmt.Errorf("caller %d err: %v", id, err)
					return
				}
				if ok {
					errCh <- fmt.Errorf("caller %d: zado -> shipped must be refused under concurrent -race", id)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatal(e)
		}
	})
}
