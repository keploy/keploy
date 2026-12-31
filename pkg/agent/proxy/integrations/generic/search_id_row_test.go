package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func decodeRowTestMsg(m models.OutputBinary) []byte {
	if m.Type == "binary" || m.Type == "base64" {
		if b, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
			return b
		}
	}
	return []byte(m.Data)
}

func TestGeneric_SearchIDvsRequestID_BehaviourParity(t *testing.T) {
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	logger := zap.NewNop()
	ctx := context.Background()

	mkRec := func(name string, req, resp []byte, ts time.Time, life models.Lifetime, maskedEmail string) *models.Mock {
		m := mkFinalReviewBinMock(name, req, resp, ts, life)
		if maskedEmail != "" {
			m.Noise = []string{maskedEmail}
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = map[string]string{}
			}
			m.Spec.Metadata["keployPII"] = "true"
			m.Spec.Metadata["keployPIINoise"] = "email"
		}
		return m
	}

	runCase := func(
		label string,
		buildReq func(fieldName string, idx int) []byte,
		buildResp func(idx int) []byte,
		masked bool,
		phase string,
		liveIdx int,
		wantHead *bool,
		wantResp []byte,
	) {
		var rows [2]string
		var headGot [2]bool
		for fi, field := range []string{"request_id", "search_id"} {
			const nRec = 20
			bg := make([]*models.Mock, 0, nRec)
			bgNames := make([]string, 0, nRec)
			for i := 0; i < nRec; i++ {
				em := ""
				if masked {
					em = fmt.Sprintf("mask-%02d@example.test", i)
				}
				m := mkRec(
					fmt.Sprintf("r-%s-%02d", field, i),
					buildReq(field, i),
					buildResp(i),
					recTS.Add(time.Duration(20+i)*time.Second),
					models.LifetimeSession,
					em,
				)
				bg = append(bg, m)
				bgNames = append(bgNames, m.Name)
			}
			t1 := mkRec("t1-mark", []byte("T1\n"), []byte("OK\n"), recTS.Add(10*time.Second), models.LifetimePerTest, "")
			t2 := mkRec("t2-mark", []byte("T2\n"), []byte("OK\n"), recTS.Add(50*time.Second), models.LifetimePerTest, "")
			ownMocks := []*models.Mock{t1, t2}
			var t2Own []*models.Mock
			if phase == "open_spent_own" {
				em := ""
				if masked {
					em = "mask-own@example.test"
				}
				own := mkRec("t2-own-0", buildReq(field, 900), buildResp(900), recTS.Add(51*time.Second), models.LifetimePerTest, em)
				ownMocks = append(ownMocks, own)
				t2Own = []*models.Mock{t2, own}
			} else {
				t2Own = []*models.Mock{t2}
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 50 * time.Second}, 5*time.Second)
			allRec := append(append([]*models.Mock{}, ownMocks...), bg...)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, rec := range allRec {
					r := rec
					if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(ownMocks, bg, models.BaseTime, recTS.Add(time.Hour))

			switch phase {
			case "start":
				mm.ServeExactPool("startup", bgNames)
			case "gap":
				mm.ServeExactTest("test-1", []*models.Mock{t1})
				mm.ServeExactPool("after-test-1", bgNames)
			case "open":
				mm.ServeExactTest("test-1", []*models.Mock{t1})
				mm.ServeExactPool("after-test-1", bgNames)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", t2Own)
			case "open_spent_own":
				mm.ServeExactTest("test-1", []*models.Mock{t1})
				mm.ServeExactPool("after-test-1", bgNames)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", t2Own)
				okOwn, _, errOwn := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildReq(field, 900)}, mm)
				if errOwn != nil || !okOwn {
					t.Fatalf("%s (%s): failed to spend own mock: ok=%v err=%v", label, field, okOwn, errOwn)
				}
			}

			liveReq := buildReq(field, liveIdx)
			okHead, gotPayloads, errHead := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
			if errHead != nil {
				t.Fatalf("%s (%s): head err=%v", label, field, errHead)
			}
			ok313 := generic.ReleasedOutsideMatchForTest(nil, bg, [][]byte{liveReq})
			mm.Close()
			headGot[fi] = okHead
			verdict := func(b bool) string {
				if b {
					return "SERVE"
				}
				return "REFUSE"
			}
			rows[fi] = fmt.Sprintf("%s: head=%s released=%s", field, verdict(okHead), verdict(ok313))
			if wantHead != nil && okHead != *wantHead {
				t.Errorf("%s (%s): got head=%v, want %v (baseline=%v)", label, field, okHead, *wantHead, ok313)
			}
			if okHead && len(wantResp) > 0 {
				var gotBytes []byte
				for _, p := range gotPayloads {
					for _, m := range p.Message {
						gotBytes = append(gotBytes, decodeRowTestMsg(m)...)
					}
				}
				if !bytes.Equal(gotBytes, wantResp) {
					t.Errorf("%s (%s): served WRONG customer row (got %dB != want %dB)", label, field, len(gotBytes), len(wantResp))
				}
			}
		}
		t.Logf("ROW %-44s | %-28s | %s", label, rows[0], rows[1])
		if headGot[0] != headGot[1] {
			t.Errorf("%s: field-name divergence request_id=%v != search_id=%v", label, headGot[0], headGot[1])
		}
	}

	wantServe := true
	wantRefuse := false

	// 1. newid- Generic JSON (short + normal length)
	newidShortReq := func(field string, idx int) []byte {
		u := sqlsMakeHighEntropyV4UUID(uint64(10000 + idx))
		return []byte(fmt.Sprintf(`{"query":"open orders",%q:%q}`, field, u))
	}
	newidLongReq := func(field string, idx int) []byte {
		u := sqlsMakeHighEntropyV4UUID(uint64(20000 + idx))
		return []byte(fmt.Sprintf(`{"endpoint":"/api/v1/orders/search","tenant":"acme-shop","query":"open orders",%q:%q}`, field, u))
	}
	sameResp := func(_ int) []byte { return []byte(`{"ok":true}`) }
	for _, ph := range []string{"start", "gap", "open"} {
		runCase("newid-gen-json-short/"+ph, newidShortReq, sameResp, false, ph, 999, nil, nil)
		runCase("newid-gen-json-long/"+ph, newidLongReq, sameResp, false, ph, 999, &wantServe, sameResp(0))
	}

	// 2. newid- MS-TDS (all recorded answers equal -> SERVE in all phases)
	newidTDSReq := func(field string, idx int) []byte {
		u := sqlsMakeHighEntropyV4UUID(uint64(30000 + idx))
		filter := fmt.Sprintf(`{"query":"open orders",%q:%q}`, field, u)
		return buildTDSPauseRPC(
			`SELECT COUNT(*) FROM dbo.orders WHERE status = JSON_VALUE(@p1, '$.query')`,
			`@p1 nvarchar(4000)`,
			[]string{"@p1"},
			[]string{filter},
		)
	}
	sameTDSResp := func(_ int) []byte { return mkSQLSRowU32Resp(1, 0) }
	for _, ph := range []string{"start", "gap", "open", "open_spent_own"} {
		runCase("newid-mssql-json/"+ph, newidTDSReq, sameTDSResp, false, ph, 999, &wantServe, sameTDSResp(0))
	}

	// 3. Recorded customer + fresh ID (clear customer compared and equal -> SERVE exact customer row)
	custJSONReq := func(masked bool) func(string, int) []byte {
		return func(field string, idx int) []byte {
			custIdx := idx
			if idx == 999 {
				custIdx = 5
			}
			u := sqlsMakeHighEntropyV4UUID(uint64(40000 + idx))
			if masked {
				em := fmt.Sprintf("mask-%02d@example.test", custIdx)
				if idx == 999 {
					em = "live-other@example.test"
				}
				return []byte(fmt.Sprintf(`{"endpoint":"/api/v1/customers","customer_id":"cust-%02d","email":%q,%q:%q}`, custIdx, em, field, u))
			}
			return []byte(fmt.Sprintf(`{"endpoint":"/api/v1/customers","customer_id":"cust-%02d",%q:%q}`, custIdx, field, u))
		}
	}
	custResp := func(idx int) []byte { return []byte(fmt.Sprintf(`{"row":%d}`, idx)) }
	for _, ph := range []string{"gap", "open"} {
		runCase("cust-gen-json-unmasked/"+ph, custJSONReq(false), custResp, false, ph, 999, &wantServe, custResp(5))
		runCase("cust-gen-json-masked/"+ph, custJSONReq(true), custResp, true, ph, 999, &wantServe, custResp(5))
	}

	custTDSReq := func(masked bool, custOverride int) func(string, int) []byte {
		return func(field string, idx int) []byte {
			custIdx := idx
			if idx == 999 {
				custIdx = custOverride
			}
			u := sqlsMakeHighEntropyV4UUID(uint64(50000 + idx))
			var filter string
			if masked {
				em := fmt.Sprintf("mask-%02d@example.test", custIdx)
				if idx == 999 {
					em = "live-other@example.test"
				}
				filter = fmt.Sprintf(`{"customer_id":"cust-%02d","email":%q,%q:%q}`, custIdx, em, field, u)
			} else {
				filter = fmt.Sprintf(`{"customer_id":"cust-%02d",%q:%q}`, custIdx, field, u)
			}
			return buildTDSPauseRPC(
				`SELECT id, total FROM dbo.orders WHERE customer_id = JSON_VALUE(@p1, '$.customer_id')`,
				`@p1 nvarchar(4000)`,
				[]string{"@p1"},
				[]string{filter},
			)
		}
	}
	custTDSResp := func(idx int) []byte { return mkSQLSRowU32Resp(uint16(1+idx), uint32(1000+idx)) }
	for _, ph := range []string{"gap", "open", "open_spent_own"} {
		runCase("cust-mssql-unmasked/"+ph, custTDSReq(false, 5), custTDSResp, false, ph, 999, &wantServe, custTDSResp(5))
		runCase("cust-mssql-masked/"+ph, custTDSReq(true, 5), custTDSResp, true, ph, 999, &wantServe, custTDSResp(5))
	}

	// 4. Guard Condition 1A: unknown clear customer + fresh search_id/request_id -> MUST REFUSE (never another customer's row)
	for _, ph := range []string{"gap", "open"} {
		runCase("guard-unknown-cust-mssql-unmasked/"+ph, custTDSReq(false, 99), custTDSResp, false, ph, 999, &wantRefuse, nil)
		runCase("guard-unknown-cust-mssql-masked/"+ph, custTDSReq(true, 99), custTDSResp, true, ph, 999, &wantRefuse, nil)
	}

	// 5. Guard Condition 1B: single UUID field with DIFFERENT answers (no equal clear customer) -> MUST REFUSE
	singleUUIDDiffReq := func(field string, idx int) []byte {
		u := sqlsMakeHighEntropyV4UUID(uint64(60000 + idx))
		filter := fmt.Sprintf(`{%q:%q}`, field, u)
		return buildTDSPauseRPC(
			`SELECT id, total FROM dbo.orders WHERE trace_ref = JSON_VALUE(@p1, '$.id')`,
			`@p1 nvarchar(4000)`,
			[]string{"@p1"},
			[]string{filter},
		)
	}
	for _, ph := range []string{"gap", "open"} {
		runCase("guard-single-uuid-diff-answers/"+ph, singleUUIDDiffReq, custTDSResp, false, ph, 999, &wantRefuse, nil)
	}

	// 6. Guard Condition 1C: two UUID fields (customer_uuid + search_id) with DIFFERENT answers
	twoUUIDsReq := func(custOverride int) func(string, int) []byte {
		return func(field string, idx int) []byte {
			custIdx := idx
			if idx == 999 {
				custIdx = custOverride
			}
			custU := sqlsMakeHighEntropyV4UUID(uint64(70000 + custIdx))
			reqU := sqlsMakeHighEntropyV4UUID(uint64(80000 + idx))
			filter := fmt.Sprintf(`{"customer_uuid":%q,%q:%q}`, custU, field, reqU)
			return buildTDSPauseRPC(
				`SELECT id, total FROM dbo.orders WHERE customer_uuid = JSON_VALUE(@p1, '$.customer_uuid')`,
				`@p1 nvarchar(4000)`,
				[]string{"@p1"},
				[]string{filter},
			)
		}
	}
	runCase("guard-two-uuids-known-cust/open", twoUUIDsReq(5), custTDSResp, false, "open", 999, &wantServe, custTDSResp(5))
	runCase("guard-two-uuids-unknown-cust/open", twoUUIDsReq(99), custTDSResp, false, "open", 999, &wantRefuse, nil)

	// 7. Condition 2: bare receipt write with search_id vs request_id -> SERVE matching baseline
	bareReceiptReq := func(field string, idx int) []byte {
		u := sqlsMakeHighEntropyV4UUID(uint64(90000 + idx))
		filter := fmt.Sprintf(`{"event":"beat",%q:%q}`, field, u)
		return buildTDSPauseRPC(
			`INSERT INTO dbo.audit_beats (payload) VALUES (@p1)`,
			`@p1 nvarchar(4000)`,
			[]string{"@p1"},
			[]string{filter},
		)
	}
	bareReceiptResp := func(_ int) []byte {
		// Standard MS-TDS bare DONE receipt (1 row affected, no result set)
		return []byte{
			0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00,
			0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
	}
	runCase("cond2-bare-receipt-write-mssql/gap", bareReceiptReq, bareReceiptResp, false, "gap", 999, &wantServe, bareReceiptResp(0))
}
