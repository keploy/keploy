package generic_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSRPCSpExecuteSQLC6(stmt, decl string, params ...struct{ name, val string }) []byte {
	encodeUTF16 := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:], v)
		}
		return b
	}
	appendNVarCharParam := func(dst []byte, name, val string) []byte {
		nameU16 := encodeUTF16(name)
		dst = append(dst, byte(len(nameU16)/2))
		dst = append(dst, nameU16...)
		dst = append(dst, 0x00)       // status flags
		dst = append(dst, 0xE7)       // NVARCHARTYPE
		dst = append(dst, 0x00, 0x04) // maxLen=1024
		dst = append(dst, 0x09, 0x04, 0xD0, 0x00, 0x34)
		valU16 := encodeUTF16(val)
		var lb [2]byte
		binary.LittleEndian.PutUint16(lb[:], uint16(len(valU16)))
		dst = append(dst, lb[:]...)
		dst = append(dst, valU16...)
		return dst
	}

	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	var payload []byte
	payload = append(payload, allHdr...)
	// ProcID switch (0xFFFF) + sp_executesql (10) + OptionFlags (0x0000).
	payload = append(payload, 0xFF, 0xFF, 0x0A, 0x00, 0x00, 0x00)
	payload = appendNVarCharParam(payload, "", stmt)
	payload = appendNVarCharParam(payload, "", decl)
	for _, p := range params {
		payload = appendNVarCharParam(payload, p.name, p.val)
	}

	pkt := make([]byte, 8+len(payload))
	pkt[0] = 0x03 // TDS RPC
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], payload)
	return pkt
}

// TestGeneric_SQLServer_NoiseReqMark_BodyStatusAndCustomerRefusal proves that
// marking body.status in Spec.ReqBodyNoise (noise.req) works across Generic
// JSON, SQL Server RPC (sp_executesql), and SQL Server SQL Batch (0x01),
// while refusing a different customer (Rules 1-4), and that unmarked refusals
// print the exact working field name (body.status), cut non-secret expected
// and actual values, and noise.req guidance instead of "Request structure
// changed".
func TestGeneric_SQLServer_NoiseReqMark_BodyStatusAndCustomerRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recT := time.Date(2026, 12, 29, 10, 5, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 5, 0, 0, time.UTC)

	checkRefusalReport := func(t *testing.T, rep *models.MockMismatchReport, wantField, wantRec, wantLive string) {
		t.Helper()
		if rep == nil {
			t.Fatalf("expected non-nil mismatch report")
		}
		if strings.Contains(rep.Diff, "Request structure changed") || strings.Contains(rep.NextSteps, "Request structure changed") {
			t.Fatalf("refusal must not fall back to generic structure message: diff=%q next=%q", rep.Diff, rep.NextSteps)
		}
		if !strings.Contains(rep.Diff, wantField) || !strings.Contains(rep.Diff, wantRec) || !strings.Contains(rep.Diff, wantLive) {
			t.Fatalf("refusal diff must name %q with %q and %q, got diff=%q diffs=%+v", wantField, wantRec, wantLive, rep.Diff, rep.FieldDiffs)
		}
		if !strings.Contains(rep.NextSteps, "noise.req") || !strings.Contains(rep.NextSteps, "- "+wantField) {
			t.Fatalf("refusal next steps must name noise.req - %s, got %q", wantField, rep.NextSteps)
		}
	}

	t.Run("tds_rpc_sp_executesql", func(t *testing.T) {
		stmt := "INSERT INTO orders (customer, status) VALUES (@p1, @p2)"
		decl := "@p1 nvarchar(64), @p2 nvarchar(64)"
		mkReq := func(cust, status string) []byte {
			return buildTDSRPCSpExecuteSQLC6(stmt, decl,
				struct{ name, val string }{"@p1", cust},
				struct{ name, val string }{"@p2", status},
			)
		}

		// 1. Unmarked: paid -> shipped MUST refuse and name body.status.
		mUnmarked := mkC5BinMock("rpc-unmarked", mkReq("cust-a", "paid"), mkTDSDoneRowCountResp(1), recT.Add(10*time.Millisecond), models.LifetimePerTest, true)
		windows := []models.TestWindow{{TestCase: "test-1", Start: recT, End: recT.Add(5 * time.Second)}}
		mmUn := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), []*models.Mock{mUnmarked}, nil, []*models.Mock{mUnmarked})
		liveShipped := mkReq("cust-a", "shipped")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveShipped}, mmUn); err != nil || ok {
			t.Fatalf("unmarked SQL Server RPC paid->shipped must refuse, got ok=%v err=%v", ok, err)
		}
		rep := generic.BuildGenericMismatchReportForTest(ctx, [][]byte{liveShipped}, mmUn, []*models.Mock{mUnmarked})
		checkRefusalReport(t, rep, "body.status", "paid", "shipped")

		// 2. Marked with body.status: 19/19 calls with cust-a + changed status
		// MUST serve, while a different customer (cust-other) MUST still refuse.
		const n = 19
		own := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			m := mkC5BinMock(fmt.Sprintf("rpc-marked-%02d", i), mkReq("cust-a", "paid"), mkTDSDoneRowCountResp(uint64(i+1)), recT.Add(time.Duration(i+1)*10*time.Millisecond), models.LifetimePerTest, true)
			m.Spec.ReqBodyNoise = map[string][]string{"body.status": nil}
			own = append(own, m)
		}
		mOtherRec := mkC5BinMock("rpc-other-rec", mkReq("cust-b", "paid"), mkTDSDoneRowCountResp(99), recT.Add(20*time.Second), models.LifetimePerTest, true)
		all := append(append([]*models.Mock(nil), own...), mOtherRec)
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), own, nil, all)

		// Another customer on the same marked shape MUST still refuse (Rules 1-4).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("cust-other", "shipped")}, mm); err != nil || ok {
			t.Fatalf("marked body.status must still refuse different customer cust-other, got ok=%v err=%v", ok, err)
		}
		for i := 0; i < n; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("cust-a", fmt.Sprintf("shipped-%02d", i))}, mm)
			if err != nil || !ok {
				t.Fatalf("marked body.status SQL Server RPC call %d: want confirmed, got ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("tds_sql_batch", func(t *testing.T) {
		mkReq := func(cust, status string) []byte {
			return buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (customer, status) VALUES ('%s', '%s')", cust, status))
		}
		mUnmarked := mkC5BinMock("batch-unmarked", mkReq("cust-a", "paid"), mkTDSDoneRowCountResp(1), recT.Add(10*time.Millisecond), models.LifetimePerTest, true)
		windows := []models.TestWindow{{TestCase: "test-1", Start: recT, End: recT.Add(5 * time.Second)}}
		mmUn := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), []*models.Mock{mUnmarked}, nil, []*models.Mock{mUnmarked})
		liveShipped := mkReq("cust-a", "shipped")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveShipped}, mmUn); err != nil || ok {
			t.Fatalf("unmarked SQL Server Batch paid->shipped must refuse, got ok=%v err=%v", ok, err)
		}
		rep := generic.BuildGenericMismatchReportForTest(ctx, [][]byte{liveShipped}, mmUn, []*models.Mock{mUnmarked})
		checkRefusalReport(t, rep, "body.status", "paid", "shipped")

		mMarked := mkC5BinMock("batch-marked", mkReq("cust-a", "paid"), mkTDSDoneRowCountResp(1), recT.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mMarked.Spec.ReqBodyNoise = map[string][]string{"body.status": nil}
		mOther := mkC5BinMock("batch-other", mkReq("cust-b", "paid"), mkTDSDoneRowCountResp(2), recT.Add(20*time.Second), models.LifetimePerTest, true)
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), []*models.Mock{mMarked}, nil, []*models.Mock{mMarked, mOther})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("cust-other", "shipped")}, mm); err != nil || ok {
			t.Fatalf("marked SQL Server Batch must refuse different customer cust-other, got ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveShipped}, mm); err != nil || !ok {
			t.Fatalf("marked SQL Server Batch body.status must confirm, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("generic_json_and_secret_redaction", func(t *testing.T) {
		mUnmarked := mkC5BinMock("json-unmarked", []byte(`{"op":"write","customer":"cust-a","status":"paid","token":"Bearer eyJrecSecretTokenValue123456"}`), []byte("OK"), recT.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mUnmarked.Noise = []string{"^Bearer eyJrecSecretTokenValue123456$"}
		windows := []models.TestWindow{{TestCase: "test-1", Start: recT, End: recT.Add(5 * time.Second)}}
		mmUn := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), []*models.Mock{mUnmarked}, nil, []*models.Mock{mUnmarked})
		live := []byte(`{"op":"write","customer":"cust-a","status":"shipped","token":"Bearer eyJliveSecretTokenValue987654"}`)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mmUn); err != nil || ok {
			t.Fatalf("unmarked Generic JSON paid->shipped must refuse, got ok=%v err=%v", ok, err)
		}
		rep := generic.BuildGenericMismatchReportForTest(ctx, [][]byte{live}, mmUn, []*models.Mock{mUnmarked})
		checkRefusalReport(t, rep, "body.status", "paid", "shipped")
		rendered := fmt.Sprintf("%+v", *rep)
		for _, secret := range []string{"eyJrecSecretTokenValue123456", "eyJliveSecretTokenValue987654"} {
			if strings.Contains(rendered, secret) {
				t.Fatalf("refusal report leaked secret %q: %s", secret, rendered)
			}
		}

		// All-redacted diff: only a secret field differs -> NextSteps must still
		// give an explicit re-record hint rather than "Request structure changed".
		liveOnlySecret := []byte(`{"op":"write","customer":"cust-a","status":"paid","token":"Bearer eyJliveSecretTokenValue987654"}`)
		repSecret := generic.BuildGenericMismatchReportForTest(ctx, [][]byte{liveOnlySecret}, mmUn, []*models.Mock{mUnmarked})
		if repSecret == nil || strings.Contains(repSecret.NextSteps, "Request structure changed") || !strings.Contains(repSecret.NextSteps, "masked or secret") {
			t.Fatalf("all-redacted refusal must give explicit re-record hint, got %+v", repSecret)
		}
		if strings.Contains(fmt.Sprintf("%+v", *repSecret), "eyJliveSecretTokenValue987654") {
			t.Fatalf("all-redacted refusal leaked secret token: %+v", repSecret)
		}

		mMarked := mkC5BinMock("json-marked", []byte(`{"op":"write","customer":"cust-a","status":"paid"}`), []byte("OK-1"), recT.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mMarked.Spec.ReqBodyNoise = map[string][]string{"body.status": nil}
		mOther := mkC5BinMock("json-other", []byte(`{"op":"write","customer":"cust-b","status":"paid"}`), []byte("OK-2"), recT.Add(20*time.Second), models.LifetimePerTest, true)
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT, recT.Add(5*time.Second), []*models.Mock{mMarked}, nil, []*models.Mock{mMarked, mOther})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","customer":"cust-other","status":"shipped"}`)}, mm); err != nil || ok {
			t.Fatalf("marked Generic JSON must refuse different customer cust-other, got ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","customer":"cust-a","status":"shipped"}`)}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OK-1" {
			t.Fatalf("marked Generic JSON body.status must confirm OK-1, got ok=%v %q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})
}
