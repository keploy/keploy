package generic_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSSQLBatchPacketC5(sql string) []byte {
	utf16 := make([]byte, len(sql)*2)
	for i := 0; i < len(sql); i++ {
		utf16[i*2] = sql[i]
		utf16[i*2+1] = 0
	}
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	totalLen := 8 + len(allHdr) + len(utf16)
	pkt := make([]byte, totalLen)
	pkt[0] = 0x01
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	copy(pkt[8:], allHdr)
	copy(pkt[8+len(allHdr):], utf16)
	return pkt
}

func mkC5TextMock(name, req, resp string, ts time.Time, lt models.Lifetime, filtered bool) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(1 * time.Millisecond),
			Metadata:         map[string]string{"type": "generic"},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   lt,
			IsFiltered: filtered,
		},
	}
}

func mkC5BinMock(name string, req, resp []byte, ts time.Time, lt models.Lifetime, filtered bool) *models.Mock {
	m := mkFinalReviewBinMock(name, req, resp, ts, lt)
	m.TestModeInfo.IsFiltered = filtered
	return m
}

func respTextOfC5(resp []models.Payload) string {
	if len(resp) == 0 || len(resp[0].Message) == 0 {
		return ""
	}
	return resp[0].Message[0].Data
}

func newC5OpenTestManager(t *testing.T, logger *zap.Logger, liveNow time.Time, windows []models.TestWindow, openTestName string, openStart, openEnd time.Time, own, bg, all []*models.Mock) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	if len(windows) > 0 {
		mm.SeedRecordedWindows(windows)
	}
	if len(all) == 0 {
		all = append(append([]*models.Mock(nil), own...), bg...)
	}
	seedRecordedAllForTest(mm, all)
	mm.SetMocksWithWindow(all, bg, models.BaseTime, liveNow)
	mm.SetMocksWithWindow(own, bg, openStart, openEnd)
	mm.ServeExactTest(openTestName, own)
	return mm
}

func TestGeneric_OpenTest_Commit5_OrdTwice_SQLServer_UnmarkedAndMarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	for _, marked := range []bool{false, true} {
		label := "unmarked"
		if marked {
			label = "marked"
		}
		t.Run(label, func(t *testing.T) {
			recOrd := "ORD-20261229-1001"
			liveOrd := "ORD-20261230-4821"

			recOrderSQL := fmt.Sprintf("INSERT INTO orders (order_no, total_cents) VALUES ('%s', 500)", recOrd)
			recLineSQL := fmt.Sprintf("INSERT INTO order_lines (order_no, sku) VALUES ('%s', 'SKU-A')", recOrd)
			liveOrderSQL := fmt.Sprintf("INSERT INTO orders (order_no, total_cents) VALUES ('%s', 500)", liveOrd)
			liveLineSQL := fmt.Sprintf("INSERT INTO order_lines (order_no, sku) VALUES ('%s', 'SKU-A')", liveOrd)

			mOrder := mkC5BinMock("ord-1", buildTDSSQLBatchPacketC5(recOrderSQL), mkTDSDoneRowCountResp(1), recTS.Add(10*time.Millisecond), models.LifetimePerTest, true)
			mLine := mkC5BinMock("line-1", buildTDSSQLBatchPacketC5(recLineSQL), mkTDSDoneRowCountResp(1), recTS.Add(20*time.Millisecond), models.LifetimePerTest, true)
			if marked {
				mOrder.Noise = []string{"^" + recOrd + "$"}
				mLine.Noise = []string{"^" + recOrd + "$"}
			}

			own := []*models.Mock{mOrder, mLine}
			win := []models.TestWindow{{TestCase: "test-1", Start: recTS, End: recTS.Add(1 * time.Second)}}
			mm := newC5OpenTestManager(t, logger, liveNow, win, "test-1", recTS, recTS.Add(1*time.Second), own, nil, own)

			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(liveOrderSQL)}, mm)
			if err1 != nil || !ok1 {
				t.Fatalf("ordtwice %s order write: want served, got ok=%v err=%v", label, ok1, err1)
			}
			if rc := decodeTDSDoneRowCount(t, resp1); rc != 1 {
				t.Fatalf("ordtwice %s order write: want DONE rc=1, got rc=%d", label, rc)
			}

			ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(liveLineSQL)}, mm)
			if err2 != nil || !ok2 {
				t.Fatalf("ordtwice %s line write: want served, got ok=%v err=%v", label, ok2, err2)
			}
			if rc := decodeTDSDoneRowCount(t, resp2); rc != 1 {
				t.Fatalf("ordtwice %s line write: want DONE rc=1, got rc=%d", label, rc)
			}
		})
	}
}

func TestGeneric_OpenTest_Commit5_OrdBatchN_RecordedOrder_BodyCompared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("generic_same_statement_N1_N1_N2_N2_answers_1_2_3_4", func(t *testing.T) {
		m1 := mkC5TextMock("o1-a", `{"op":"line","order_no":"ORD-20261229-1001"}`, "ans-1", recTS.Add(10*time.Millisecond), models.LifetimePerTest, true)
		m2 := mkC5TextMock("o1-b", `{"op":"line","order_no":"ORD-20261229-1001"}`, "ans-2", recTS.Add(20*time.Millisecond), models.LifetimePerTest, true)
		m3 := mkC5TextMock("o2-a", `{"op":"line","order_no":"ORD-20261229-2002"}`, "ans-3", recTS.Add(30*time.Millisecond), models.LifetimePerTest, true)
		m4 := mkC5TextMock("o2-b", `{"op":"line","order_no":"ORD-20261229-2002"}`, "ans-4", recTS.Add(40*time.Millisecond), models.LifetimePerTest, true)

		own := []*models.Mock{m1, m2, m3, m4}
		win := []models.TestWindow{{TestCase: "test-1", Start: recTS, End: recTS.Add(1 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, win, "test-1", recTS, recTS.Add(1*time.Second), own, nil, own)

		liveCalls := []struct {
			body string
			want string
		}{
			{`{"op":"line","order_no":"ORD-20261230-8881"}`, "ans-1"},
			{`{"op":"line","order_no":"ORD-20261230-8881"}`, "ans-2"},
			{`{"op":"line","order_no":"ORD-20261230-8882"}`, "ans-3"},
			{`{"op":"line","order_no":"ORD-20261230-8882"}`, "ans-4"},
		}
		for i, c := range liveCalls {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(c.body)}, mm)
			if err != nil || !ok || respTextOfC5(resp) != c.want {
				t.Fatalf("call %d (%s): want ok=true %q, got ok=%v %q err=%v", i+1, c.body, c.want, ok, respTextOfC5(resp), err)
			}
		}
	})

	t.Run("sqlserver_order_then_line_two_orders", func(t *testing.T) {
		m1 := mkC5BinMock("s-o1", buildTDSSQLBatchPacketC5("INSERT INTO orders (order_no) VALUES ('ORD-20261229-1001')"), mkTDSDoneRowCountResp(11), recTS.Add(10*time.Millisecond), models.LifetimePerTest, true)
		m2 := mkC5BinMock("s-l1", buildTDSSQLBatchPacketC5("INSERT INTO order_lines (order_no) VALUES ('ORD-20261229-1001')"), mkTDSDoneRowCountResp(12), recTS.Add(20*time.Millisecond), models.LifetimePerTest, true)
		m3 := mkC5BinMock("s-o2", buildTDSSQLBatchPacketC5("INSERT INTO orders (order_no) VALUES ('ORD-20261229-2002')"), mkTDSDoneRowCountResp(21), recTS.Add(30*time.Millisecond), models.LifetimePerTest, true)
		m4 := mkC5BinMock("s-l2", buildTDSSQLBatchPacketC5("INSERT INTO order_lines (order_no) VALUES ('ORD-20261229-2002')"), mkTDSDoneRowCountResp(22), recTS.Add(40*time.Millisecond), models.LifetimePerTest, true)

		own := []*models.Mock{m1, m2, m3, m4}
		win := []models.TestWindow{{TestCase: "test-1", Start: recTS, End: recTS.Add(1 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, win, "test-1", recTS, recTS.Add(1*time.Second), own, nil, own)

		calls := []struct {
			sql  string
			want uint64
		}{
			{"INSERT INTO orders (order_no) VALUES ('ORD-20261230-8881')", 11},
			{"INSERT INTO order_lines (order_no) VALUES ('ORD-20261230-8881')", 12},
			{"INSERT INTO orders (order_no) VALUES ('ORD-20261230-8882')", 21},
			{"INSERT INTO order_lines (order_no) VALUES ('ORD-20261230-8882')", 22},
		}
		for i, c := range calls {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(c.sql)}, mm)
			if err != nil || !ok {
				t.Fatalf("call %d (%s): want served, got ok=%v err=%v", i+1, c.sql, ok, err)
			}
			if rc := decodeTDSDoneRowCount(t, resp); rc != c.want {
				t.Fatalf("call %d: want rc=%d, got rc=%d", i+1, c.want, rc)
			}
		}
	})
}

func TestGeneric_OpenTest_Commit5_CustPod3n_ThreeForms_UnmarkedMarkedMasked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	forms := []struct {
		name  string
		custA string
		custB string
		custC string
	}{
		{"words", "cust-a", "cust-b", "cust-c"},
		{"prefixed_num", "cust-24567", "cust-24568", "cust-99999"},
		{"dated_num", "cust-20261229-00017", "cust-20261229-00018", "cust-20261230-00099"},
	}

	for _, f := range forms {
		for _, mode := range []string{"unmarked", "marked", "masked"} {
			t.Run(f.name+"/"+mode, func(t *testing.T) {
				mPrevA := mkC5TextMock("prev-a", fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-001"}`, f.custA), "row-a", t0.Add(100*time.Millisecond), models.LifetimePerTest, false)
				mPrevB := mkC5TextMock("prev-b", fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-001"}`, f.custB), "row-b", t0.Add(200*time.Millisecond), models.LifetimePerTest, false)

				tOpen := t0.Add(5 * time.Second)
				mOpenA1 := mkC5TextMock("open-a1", fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-001"}`, f.custA), "open-row-a1", tOpen.Add(100*time.Millisecond), models.LifetimePerTest, true)
				mOpenA2 := mkC5TextMock("open-a2", fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-002"}`, f.custA), "open-row-a2", tOpen.Add(200*time.Millisecond), models.LifetimePerTest, true)
				mOpenB1 := mkC5TextMock("open-b1", fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-003"}`, f.custB), "open-row-b1", tOpen.Add(300*time.Millisecond), models.LifetimePerTest, true)

				allMocks := []*models.Mock{mPrevA, mPrevB, mOpenA1, mOpenA2, mOpenB1}
				for _, m := range allMocks {
					switch mode {
					case "marked":
						if strings.Contains(m.Spec.GenericRequests[0].Message[0].Data, f.custA) {
							m.Spec.ReqBodyNoise = map[string][]string{"body.customer": {f.custA}}
						} else {
							m.Spec.ReqBodyNoise = map[string][]string{"body.customer": {f.custB}}
						}
					case "masked":
						m.Spec.Metadata["keployPII"] = "true"
						m.Spec.Metadata["keployPIIFields"] = "phone: generic.p1.phone"
					}
				}

				own := []*models.Mock{mOpenA1, mOpenA2, mOpenB1}
				wins := []models.TestWindow{
					{TestCase: "test-1", Start: t0, End: t0.Add(1 * time.Second)},
					{TestCase: "test-13", Start: tOpen, End: tOpen.Add(1 * time.Second)},
				}
				mm := newC5OpenTestManager(t, logger, liveNow, wins, "test-13", tOpen, tOpen.Add(1*time.Second), own, nil, allMocks)

				liveReq := fmt.Sprintf(`{"op":"get","customer":"%s","phone":"phone-001"}`, f.custC)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveReq)}, mm)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok {
					t.Fatalf("%s/%s unrecorded %s MUST refuse, got %q", f.name, mode, f.custC, respTextOfC5(resp))
				}
			})
		}
	}
}

func TestGeneric_OpenTest_Commit5_OrdReuse_And_OwnSess_And_B1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("ordreuse_test1_served_even_if_ord1_appears_in_later_test2_and_pause", func(t *testing.T) {
		m1 := mkC5TextMock("t1-1", `{"op":"write","order_no":"ORD-20261229-1001"}`, "t1-ans-1", t0.Add(10*time.Millisecond), models.LifetimePerTest, true)
		m2 := mkC5TextMock("t1-2", `{"op":"write","order_no":"ORD-20261229-1001"}`, "t1-ans-2", t0.Add(20*time.Millisecond), models.LifetimePerTest, true)
		m3 := mkC5TextMock("t1-3", `{"op":"write","order_no":"ORD-20261229-2002"}`, "t1-ans-3", t0.Add(30*time.Millisecond), models.LifetimePerTest, true)
		m4 := mkC5TextMock("t1-4", `{"op":"write","order_no":"ORD-20261229-2002"}`, "t1-ans-4", t0.Add(40*time.Millisecond), models.LifetimePerTest, true)
		mLaterT2 := mkC5TextMock("t2-pay", `{"op":"write","order_no":"ORD-20261229-1001"}`, "t2-ans", t0.Add(5500*time.Millisecond), models.LifetimePerTest, false)
		mLaterPause := mkC5TextMock("p2-wrk", `{"op":"write","order_no":"ORD-20261229-1001"}`, "p2-ans", t0.Add(7000*time.Millisecond), models.LifetimeSession, false)

		own := []*models.Mock{m1, m2, m3, m4}
		all := []*models.Mock{m1, m2, m3, m4, mLaterT2, mLaterPause}
		wins := []models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(1 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Second), End: t0.Add(6 * time.Second)},
		}
		mm := newC5OpenTestManager(t, logger, liveNow, wins, "test-1", t0, t0.Add(1*time.Second), own, nil, all)

		for i, ord := range []string{"ORD-20261230-9001", "ORD-20261230-9001", "ORD-20261230-9002", "ORD-20261230-9002"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`{"op":"write","order_no":"%s"}`, ord))}, mm)
			want := fmt.Sprintf("t1-ans-%d", i+1)
			if err != nil || !ok || respTextOfC5(resp) != want {
				t.Fatalf("ordreuse test1 call %d: want %q, got ok=%v %q err=%v", i+1, want, ok, respTextOfC5(resp), err)
			}
		}
	})

	t.Run("ownsess_inbound_uuid_step1_before_request_id_exemption", func(t *testing.T) {
		recUUID := "3f9a1c2d-4b5e-4c6f-8a7b-112233445566"
		liveCounterpart := "7e8d9c0b-1a2f-4e3d-9c8b-665544332211"
		liveWrong := "9a8b7c6d-5e4f-4a3b-8c2d-abcdef012345"

		m1 := mkC5TextMock("u-1", fmt.Sprintf("GET /u/%s", recUUID), "user-a", t0.Add(10*time.Millisecond), models.LifetimePerTest, true)
		own := []*models.Mock{m1}
		wins := []models.TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(1 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, wins, "test-1", t0, t0.Add(1*time.Second), own, nil, own)

		ks := dynamicval.NewKnownSet()
		ks.AddInbound(recUUID)
		ks.AddInboundPair(recUUID, liveCounterpart)
		mm.SetInboundOrigin(ks, false)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("GET /u/" + liveWrong)}, mm); err != nil || ok {
			t.Fatalf("inbound UUID non-counterpart MUST refuse, got ok=%v %q err=%v", ok, respTextOfC5(resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("GET /u/" + liveCounterpart)}, mm); err != nil || !ok || respTextOfC5(resp) != "user-a" {
			t.Fatalf("inbound UUID counterpart MUST serve user-a, got ok=%v %q err=%v", ok, respTextOfC5(resp), err)
		}
	})

	t.Run("B1_one_marked_field_plus_unmarked_duration_ms_12_to_15", func(t *testing.T) {
		m1 := mkC5TextMock("b1-1", `{"trace":"tr-1001","duration_ms":12,"op":"ping"}`, "pong-1", t0.Add(10*time.Millisecond), models.LifetimePerTest, true)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.trace": {"tr-1001"}}
		own := []*models.Mock{m1}
		wins := []models.TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(1 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, wins, "test-1", t0, t0.Add(1*time.Second), own, nil, own)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"trace":"tr-9999","duration_ms":15,"op":"ping"}`)}, mm)
		if err != nil || !ok || respTextOfC5(resp) != "pong-1" {
			t.Fatalf("B1 marked+duration_ms 12->15: want pong-1, got ok=%v %q err=%v", ok, respTextOfC5(resp), err)
		}
	})
}

func TestGeneric_SecretOnly_PIIOnly_Both_RealForms(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	tOpen := t0.Add(5 * time.Second)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	for _, mode := range []string{"secret_only", "pii_only", "both"} {
		t.Run(mode, func(t *testing.T) {
			mkRow := func(name, cust, email, tok, resp string, ts time.Time, filtered bool) *models.Mock {
				req := fmt.Sprintf(`{"op":"fetch","customer":%q,"email":%q,"token":%q}`, cust, email, tok)
				m := mkC5TextMock(name, req, resp, ts, models.LifetimePerTest, filtered)
				switch mode {
				case "secret_only":
					// Authentic the released version secret redaction: anchored Noise ONLY, NO redaction metadata!
					m.Spec.Metadata = nil
					m.Noise = []string{"^" + tok + "$"}
				case "pii_only":
					// Authentic the released version PII masking: keployPII + keployPIIFields ONLY, NO Noise!
					m.Spec.Metadata = map[string]string{
						"keployPII":       "v1:test",
						"keployPIIFields": "email: body.email",
					}
				case "both":
					m.Spec.Metadata = map[string]string{
						"keployPII":       "v1:test",
						"keployPIIFields": "email: body.email",
					}
					m.Noise = []string{"^" + tok + "$"}
				}
				return m
			}

			// Earlier test holds cust-24567 and cust-24568 with repeating secrets/emails.
			mPrevA := mkRow("prev-a", "cust-24567", "alice@example.com", "tok_rec_alpha_1111", "prev-row-a", t0.Add(100*time.Millisecond), false)
			mPrevB := mkRow("prev-b", "cust-24568", "bob@example.com", "tok_rec_beta_2222", "prev-row-b", t0.Add(200*time.Millisecond), false)

			// Open test repeats cust-24567 twice and has cust-24568 once (Step 2a/b/c holds for customer,
			// AND token repeats across tests too -- proving secret_only is treated as a MASK, NOT a learned mark!).
			mOpenA1 := mkRow("open-a1", "cust-24567", "alice@example.com", "tok_rec_alpha_1111", "open-row-a1", tOpen.Add(100*time.Millisecond), true)
			mOpenA2 := mkRow("open-a2", "cust-24567", "alice2@example.com", "tok_rec_alpha_1111", "open-row-a2", tOpen.Add(200*time.Millisecond), true)
			mOpenB1 := mkRow("open-b1", "cust-24568", "bob@example.com", "tok_rec_beta_2222", "open-row-b1", tOpen.Add(300*time.Millisecond), true)

			own := []*models.Mock{mOpenA1, mOpenA2, mOpenB1}
			all := []*models.Mock{mPrevA, mPrevB, mOpenA1, mOpenA2, mOpenB1}
			wins := []models.TestWindow{
				{TestCase: "test-1", Start: t0, End: t0.Add(1 * time.Second)},
				{TestCase: "test-2", Start: tOpen, End: tOpen.Add(1 * time.Second)},
			}
			mm := newC5OpenTestManager(t, logger, liveNow, wins, "test-2", tOpen, tOpen.Add(1*time.Second), own, nil, all)

			liveEmail := "alice@example.com"
			liveTok := "tok_rec_alpha_1111"
			if mode == "secret_only" || mode == "both" {
				liveTok = "tok_live_fresh_9999"
			}
			if mode == "pii_only" || mode == "both" {
				liveEmail = "live-other@example.org"
			}

			// 1. Unrecorded customer cust-99999 MUST be refused (even with masked secret/PII).
			badReq := fmt.Sprintf(`{"op":"fetch","customer":"cust-99999","email":%q,"token":%q}`, liveEmail, liveTok)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(badReq)}, mm); err != nil || ok {
				t.Fatalf("%s unrecorded cust-99999 MUST refuse, got ok=%v %q err=%v", mode, ok, respTextOfC5(resp), err)
			}

			// 2. Recorded customer cust-24567 with fresh live secret/PII MUST be served!
			goodReq := fmt.Sprintf(`{"op":"fetch","customer":"cust-24567","email":%q,"token":%q}`, liveEmail, liveTok)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(goodReq)}, mm)
			if err != nil || !ok || respTextOfC5(resp) != "open-row-a1" {
				t.Fatalf("%s recorded cust-24567 with fresh masked value MUST serve open-row-a1, got ok=%v %q err=%v", mode, ok, respTextOfC5(resp), err)
			}
		})
	}
}

func TestGeneric_StartID_12Callers_MultiCustomer_BodyCompared_ReadAndWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(2 * time.Hour)

	// Before test-1 (app start): 4 distinct customers each with their own answer,
	// queried concurrently by 12 callers carrying fresh per-call UUIDs (Generic JSON + SQL Server comment).
	customers := []struct {
		id     string
		recUID string
		ans    string
	}{
		{"cust-alpha", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d", "settings-alpha"},
		{"cust-bravo", "2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e", "settings-bravo"},
		{"cust-charlie", "3c4d5e6f-7a8b-4c9d-8e1f-2a3b4c5d6e7f", "settings-charlie"},
		{"cust-delta", "4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f70", "settings-delta"},
	}

	t.Run("generic_text_read_and_bare_write_at_app_start", func(t *testing.T) {
		t1Mark := mkC5TextMock("t1-mark", "GET ping\n", "ok\n", t0.Add(30*time.Second), models.LifetimePerTest, true)
		var bg []*models.Mock
		for i, c := range customers {
			req := fmt.Sprintf(`{"op": "get", "resource": "account_settings", "service": "billing", "region": "us-east-1", "customer": %q, "request_id": %q}`+"\n", c.id, c.recUID)
			bg = append(bg, mkC5BinMock(fmt.Sprintf("start-read-%d", i), []byte(req), []byte(c.ans), t0.Add(time.Duration(i+1)*time.Second), models.LifetimeSession, false))
		}
		// Bare-receipt write at app start with an app-made order number.
		wStart := mkC5BinMock("start-write-1", []byte(`{"op": "audit_init", "service": "billing", "order_no": "ORD-20261229-1001"}`), []byte("OK\n"), t0.Add(8*time.Second), models.LifetimeSession, false)
		bg = append(bg, wStart)

		poolNames := make([]string, len(bg))
		for i, m := range bg {
			poolNames[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
		})
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Mark}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Mark}, bg, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		if !mm.BeforeFirstTest() {
			t.Fatalf("expected BeforeFirstTest() == true")
		}

		var wg sync.WaitGroup
		errCh := make(chan string, 12)
		for g := 0; g < 12; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := customers[g%len(customers)]
				liveUID := fmt.Sprintf("99%02x7c6d-5e4f-4a3b-8c2d-abcdef%06x", g+1, g+100)
				req := fmt.Sprintf(`{"op": "get", "resource": "account_settings", "service": "billing", "region": "us-east-1", "customer": %q, "request_id": %q}`+"\n", c.id, liveUID)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(req)}, mm)
				if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != c.ans {
					errCh <- fmt.Sprintf("caller %d (%s): want %q, got ok=%v %q err=%v", g, c.id, c.ans, ok, string(decodeMockRespBytes(t, resp)), err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}

		// Deterministic post-echo wave: after echo bindings are populated by the
		// first wave, every customer queried again with a fresh per-call UUID
		// MUST still get its own answer (never refused as echo_conflict).
		for i, c := range customers {
			liveUID := fmt.Sprintf("aa%02x7c6d-5e4f-4a3b-8c2d-abcdef%06x", i+20, i+200)
			req := fmt.Sprintf(`{"op": "get", "resource": "account_settings", "service": "billing", "region": "us-east-1", "customer": %q, "request_id": %q}`+"\n", c.id, liveUID)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(req)}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != c.ans {
				t.Fatalf("wave2 (%s): want %q, got ok=%v %q err=%v", c.id, c.ans, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// Bare-receipt write at app start with fresh order_no MUST confirm.
		okW, respW, errW := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op": "audit_init", "service": "billing", "order_no": "ORD-20261230-4821"}`)}, mm)
		if errW != nil || !okW || string(decodeMockRespBytes(t, respW)) != "OK\n" {
			t.Fatalf("app-start bare write: want OK, got ok=%v %q err=%v", okW, string(decodeMockRespBytes(t, respW)), errW)
		}
	})

	t.Run("ordclr_plain_ten_digit_order_twice_in_open_test_unmarked_and_marked", func(t *testing.T) {
		recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		for _, marked := range []bool{false, true} {
			name := "unmarked"
			if marked {
				name = "marked"
			}
			t.Run(name, func(t *testing.T) {
				recNum := "5000012345"
				liveNum := "5000098765"
				recOrd := buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (order_id, total_cents) VALUES ('%s', 500)", recNum))
				recLine := buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO order_lines (order_id, sku) VALUES ('%s', 'SKU-A')", recNum))
				liveOrd := buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (order_id, total_cents) VALUES ('%s', 500)", liveNum))
				liveLine := buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO order_lines (order_id, sku) VALUES ('%s', 'SKU-A')", liveNum))

				mOrd := mkC5BinMock("ordclr-1", recOrd, mkTDSDoneRowCountResp(1), recTS.Add(10*time.Millisecond), models.LifetimePerTest, true)
				mLine := mkC5BinMock("ordclr-2", recLine, mkTDSDoneRowCountResp(1), recTS.Add(20*time.Millisecond), models.LifetimePerTest, true)
				if marked {
					mOrd.Noise = []string{"^" + recNum + "$"}
					mLine.Noise = []string{"^" + recNum + "$"}
				}
				own := []*models.Mock{mOrd, mLine}
				windows := []models.TestWindow{{TestCase: "test-1", Start: recTS, End: recTS.Add(5 * time.Second)}}
				mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recTS, recTS.Add(5*time.Second), own, nil, own)

				ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOrd}, mm)
				if err1 != nil || !ok1 {
					t.Fatalf("ordclr (%s) call 1 (order %s): want confirmed, got ok=%v err=%v", name, liveNum, ok1, err1)
				}
				ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLine}, mm)
				if err2 != nil || !ok2 {
					t.Fatalf("ordclr (%s) call 2 (line %s): want confirmed, got ok=%v err=%v", name, liveNum, ok2, err2)
				}
			})
		}
	})

	t.Run("sqlserver_comment_uuid_read_and_bare_write_at_app_start", func(t *testing.T) {
		t1Mark := mkC5BinMock("t1-sql-mark", []byte("T1\n"), []byte("OK\n"), t0.Add(30*time.Second), models.LifetimePerTest, true)
		var bg []*models.Mock
		for i, c := range customers {
			sql := fmt.Sprintf("SELECT value FROM settings WHERE customer = '%s' /* req=%s */", c.id, c.recUID)
			bg = append(bg, mkC5BinMock(fmt.Sprintf("sql-start-read-%d", i), buildTDSSQLBatchPacketC5(sql), mkTwoIDRowResp(c.ans), t0.Add(time.Duration(i+1)*time.Second), models.LifetimeSession, false))
		}
		wSQL := "INSERT INTO boot_log (order_no) VALUES ('ORD-20261229-1001')"
		bg = append(bg, mkC5BinMock("sql-start-write-1", buildTDSSQLBatchPacketC5(wSQL), mkTDSDoneRowCountResp(1), t0.Add(8*time.Second), models.LifetimeSession, false))

		poolNames := make([]string, len(bg))
		for i, m := range bg {
			poolNames[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
		})
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Mark}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Mark}, bg, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		if !mm.BeforeFirstTest() {
			t.Fatalf("expected BeforeFirstTest() == true")
		}

		var wg sync.WaitGroup
		errCh := make(chan string, 12)
		for g := 0; g < 12; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := customers[g%len(customers)]
				liveUID := fmt.Sprintf("88%02x7c6d-5e4f-4a3b-8c2d-abcdef%06x", g+1, g+200)
				sql := fmt.Sprintf("SELECT value FROM settings WHERE customer = '%s' /* req=%s */", c.id, liveUID)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(sql)}, mm)
				want := string(mkTwoIDRowResp(c.ans))
				if err != nil || !ok || decodeGenericRespData(t, resp) != want {
					errCh <- fmt.Sprintf("sql caller %d (%s): want %q, got ok=%v %q err=%v", g, c.id, c.ans, ok, decodeGenericRespData(t, resp), err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}

		okW, respW, errW := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5("INSERT INTO boot_log (order_no) VALUES ('ORD-20261230-4821')")}, mm)
		if errW != nil || !okW || decodeTDSDoneRowCount(t, respW) != 1 {
			t.Fatalf("sql app-start bare write: want rc=1, got ok=%v err=%v", okW, errW)
		}
	})
}

func TestGeneric_SQLServer_LoopSkip_OwnPauseFirst_NeverBorrowsSkippedPause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(2 * time.Hour)

	delPkt := buildTDSSQLBatchPacketC5("DELETE TOP (3) FROM queue WHERE done = 1")
	t1Mark := mkC5BinMock("ls-t1", []byte("T1\n"), []byte("OK\n"), t0.Add(11*time.Second), models.LifetimePerTest, true)
	t2Mark := mkC5BinMock("ls-t2", []byte("T2\n"), []byte("OK\n"), t0.Add(31*time.Second), models.LifetimePerTest, true)
	t3Mark := mkC5BinMock("ls-t3", []byte("T3\n"), []byte("OK\n"), t0.Add(51*time.Second), models.LifetimePerTest, true)

	p1_3 := mkC5BinMock("p1-3", delPkt, mkTDSDoneRowCountResp(3), t0.Add(21*time.Second), models.LifetimeSession, false)
	p1_2 := mkC5BinMock("p1-2", delPkt, mkTDSDoneRowCountResp(2), t0.Add(22*time.Second), models.LifetimeSession, false)
	p1_0 := mkC5BinMock("p1-0", delPkt, mkTDSDoneRowCountResp(0), t0.Add(23*time.Second), models.LifetimeSession, false)

	p2_3 := mkC5BinMock("p2-3", delPkt, mkTDSDoneRowCountResp(3), t0.Add(41*time.Second), models.LifetimeSession, false)
	p2_2 := mkC5BinMock("p2-2", delPkt, mkTDSDoneRowCountResp(2), t0.Add(42*time.Second), models.LifetimeSession, false)
	p2_0 := mkC5BinMock("p2-0", delPkt, mkTDSDoneRowCountResp(0), t0.Add(43*time.Second), models.LifetimeSession, false)

	p3_5 := mkC5BinMock("p3-5", delPkt, mkTDSDoneRowCountResp(5), t0.Add(61*time.Second), models.LifetimeSession, false)
	p3_0 := mkC5BinMock("p3-0", delPkt, mkTDSDoneRowCountResp(0), t0.Add(62*time.Second), models.LifetimeSession, false)

	pool := []*models.Mock{p1_3, p1_2, p1_0, p2_3, p2_2, p2_0, p3_5, p3_0}
	poolNames := make([]string, len(pool))
	for i, m := range pool {
		poolNames[i] = m.Name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
		{TestCase: "test-3", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)},
	})
	seedRecordedAllForTest(mm, append([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool...))
	mm.SetMocksWithWindow([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool, models.BaseTime, t0.Add(time.Hour))

	// Pause 1: expects 3, 2, 0, 0.
	mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
	mm.ServeExactPool("after-test-1", poolNames)
	for i, want := range []uint64{3, 2, 0, 0} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delPkt}, mm)
		if err != nil || !ok {
			t.Fatalf("pause 1 call %d: want ok=true, got ok=%v err=%v", i+1, ok, err)
		}
		if rc := decodeTDSDoneRowCount(t, resp); rc != want {
			t.Fatalf("pause 1 call %d: want rc=%d, got rc=%d", i+1, want, rc)
		}
	}

	// Skip Pause 2 completely (advance directly to Pause 3 after test-3).
	// Pause 3 MUST serve its OWN 5, 0, then repeat its OWN 0 forever -- NEVER Pause 2's 3!
	mm.ServeExactTest("test-3", []*models.Mock{t3Mark})
	mm.ServeExactPool("after-test-3", poolNames)
	for i, want := range []uint64{5, 0, 0, 0} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delPkt}, mm)
		if err != nil || !ok {
			t.Fatalf("pause 3 call %d: want ok=true, got ok=%v err=%v", i+1, ok, err)
		}
		if rc := decodeTDSDoneRowCount(t, resp); rc != want {
			t.Fatalf("pause 3 call %d: want rc=%d, got rc=%d", i+1, want, rc)
		}
	}
}

func TestGeneric_Pause_OrdTwiceP_SQLServer_And_CrossPauseCustomerRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("ordtwicep_new_order_written_twice_per_pause_confirmed", func(t *testing.T) {
		t1Mark := mkC5BinMock("otp-t1", []byte("T1\n"), []byte("OK\n"), t0.Add(11*time.Second), models.LifetimePerTest, true)
		t2Mark := mkC5BinMock("otp-t2", []byte("T2\n"), []byte("OK\n"), t0.Add(31*time.Second), models.LifetimePerTest, true)

		p1a := mkC5BinMock("p1-o1", buildTDSSQLBatchPacketC5("INSERT INTO orders (order_no) VALUES ('ORD-20261229-1001')"), mkTDSDoneRowCountResp(1), t0.Add(21*time.Second), models.LifetimeSession, false)
		p1b := mkC5BinMock("p1-l1", buildTDSSQLBatchPacketC5("INSERT INTO order_lines (order_no) VALUES ('ORD-20261229-1001')"), mkTDSDoneRowCountResp(1), t0.Add(22*time.Second), models.LifetimeSession, false)
		p2a := mkC5BinMock("p2-o2", buildTDSSQLBatchPacketC5("INSERT INTO orders (order_no) VALUES ('ORD-20261229-2002')"), mkTDSDoneRowCountResp(1), t0.Add(41*time.Second), models.LifetimeSession, false)
		p2b := mkC5BinMock("p2-l2", buildTDSSQLBatchPacketC5("INSERT INTO order_lines (order_no) VALUES ('ORD-20261229-2002')"), mkTDSDoneRowCountResp(1), t0.Add(42*time.Second), models.LifetimeSession, false)

		pool := []*models.Mock{p1a, p1b, p2a, p2b}
		poolNames := []string{p1a.Name, p1b.Name, p2a.Name, p2b.Name}
		all := append([]*models.Mock{t1Mark, t2Mark}, pool...)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
		})
		seedRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow([]*models.Mock{t1Mark, t2Mark}, pool, models.BaseTime, liveNow)

		mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
		mm.ServeExactPool("after-test-1", poolNames)
		for _, sql := range []string{
			"INSERT INTO orders (order_no) VALUES ('ORD-20261230-4821')",
			"INSERT INTO order_lines (order_no) VALUES ('ORD-20261230-4821')",
		} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(sql)}, mm)
			if err != nil || !ok || decodeTDSDoneRowCount(t, resp) != 1 {
				t.Fatalf("pause 1 %s: want served rc=1, got ok=%v err=%v", sql, ok, err)
			}
		}

		mm.ServeExactTest("test-2", []*models.Mock{t2Mark})
		mm.ServeExactPool("after-test-2", poolNames)
		for _, sql := range []string{
			"INSERT INTO orders (order_no) VALUES ('ORD-20261230-9912')",
			"INSERT INTO order_lines (order_no) VALUES ('ORD-20261230-9912')",
		} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5(sql)}, mm)
			if err != nil || !ok || decodeTDSDoneRowCount(t, resp) != 1 {
				t.Fatalf("pause 2 %s: want served rc=1, got ok=%v err=%v", sql, ok, err)
			}
		}
	})

	t.Run("cross_pause_held_customer_refused_for_stranger", func(t *testing.T) {
		t1Mark := mkC5BinMock("cpc-t1", []byte("T1\n"), []byte("OK\n"), t0.Add(11*time.Second), models.LifetimePerTest, true)
		t2Mark := mkC5BinMock("cpc-t2", []byte("T2\n"), []byte("OK\n"), t0.Add(31*time.Second), models.LifetimePerTest, true)
		t3Mark := mkC5BinMock("cpc-t3", []byte("T3\n"), []byte("OK\n"), t0.Add(51*time.Second), models.LifetimePerTest, true)

		p1 := mkC5BinMock("cpc-p1", buildTDSSQLBatchPacketC5("INSERT INTO cust_events (customer_id) VALUES ('cust-24567')"), mkTDSDoneRowCountResp(1), t0.Add(21*time.Second), models.LifetimeSession, false)
		p2 := mkC5BinMock("cpc-p2", buildTDSSQLBatchPacketC5("INSERT INTO cust_events (customer_id) VALUES ('cust-24568')"), mkTDSDoneRowCountResp(1), t0.Add(41*time.Second), models.LifetimeSession, false)
		p3 := mkC5BinMock("cpc-p3", buildTDSSQLBatchPacketC5("INSERT INTO cust_events (customer_id) VALUES ('cust-24567')"), mkTDSDoneRowCountResp(1), t0.Add(61*time.Second), models.LifetimeSession, false)

		pool := []*models.Mock{p1, p2, p3}
		poolNames := []string{p1.Name, p2.Name, p3.Name}
		all := append([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool...)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
			{TestCase: "test-3", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)},
		})
		seedRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool, models.BaseTime, liveNow)

		mm.ServeExactTest("test-3", []*models.Mock{t3Mark})
		mm.ServeExactPool("after-test-3", poolNames)
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSSQLBatchPacketC5("INSERT INTO cust_events (customer_id) VALUES ('cust-99999')")}, mm)
		if err != nil || ok {
			t.Fatalf("cross-pause held customer stranger cust-99999 MUST refuse, got ok=%v err=%v", ok, err)
		}
	})
}
