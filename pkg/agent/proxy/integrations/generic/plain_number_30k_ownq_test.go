package generic

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildPlainCustTDSSelectRPC(custID int, reqUUID string) []byte {
	return mkTDSRPCSpExecuteSQL(
		0x01,
		"SELECT c.body FROM dbo.customers c WHERE c.id = @p1 AND c.req_id = @p2",
		"@p1 bigint,@p2 nvarchar(64)",
		mkTDSRPCParamBigInt("@p1", int64(custID)),
		mkTDSRPCParamNVarChar("@p2", reqUUID),
	)
}

func makePlainCustTDSMock(name string, custID int, reqUUID string, at time.Time) *models.Mock {
	reqBytes := buildPlainCustTDSSelectRPC(custID, reqUUID)
	respBytes := buildTDSRowResp(fmt.Sprintf("own-%d", custID))
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "config",
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString(reqBytes)},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString(respBytes)},
					},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: false,
		},
	}
}

func decodeTDSGenericRespBody(resps []models.Payload) string {
	var sb strings.Builder
	for _, p := range resps {
		for _, m := range p.Message {
			if m.Type == "binary" {
				if raw, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
					sb.Write(raw)
				}
			} else {
				sb.WriteString(m.Data)
			}
		}
	}
	return sb.String()
}

// TestGenericReadCandidateSafeSlotsMatch_NeverSkipsDifferingPlainNumberWhenPosUnsafe
// proves that even when ShapeBucketIndex marks a slot position PosUnsafe(p)=true
// (for example, plain customer numbers in a multi-recording shape),
// genericReadCandidateSafeSlotsMatch NEVER skips comparing the value and NEVER
// admits a differing unmasked customer number.
func TestGenericReadCandidateSafeSlotsMatch_NeverSkipsDifferingPlainNumberWhenPosUnsafe(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	recA := makePlainCustTDSMock("m-1000004", 1000004, "11111111-1111-4111-8111-000000000001", base)
	recB := makePlainCustTDSMock("m-3000149", 3000149, "11111111-1111-4111-8111-000000000002", base.Add(time.Second))

	liveReq := buildPlainCustTDSSelectRPC(1000004, "99999999-9999-4999-8999-000000000001")
	live, ok := ExtractGenericShapeBucketLive([][]byte{liveReq}, liveReq, nil, 0)
	if !ok {
		t.Fatalf("ExtractGenericShapeBucketLive failed for TDS RPC select")
	}

	recs := []*models.Mock{recA, recB}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), nil, integrations.ShapeBucketConfig{
		Kind:    models.GENERIC,
		SubKind: genericShapeBucketSubKind,
		IsWrite: live.IsWrite,
		ViewTag: "unit_posunsafe_plain_num",
		Shape:   live.ShapeKey,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range recs {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return ExtractGenericShapeBucketMock(m, live.ShapeKey)
		},
	})
	if err != nil || idx == nil {
		t.Fatalf("GetOrBuildShapeBucketIndex failed: idx=%v err=%v", idx, err)
	}
	if !idx.PosUnsafe(0) {
		t.Fatalf("expected plain integer customer ID slot 0 to be PosUnsafe(0)=true in ShapeBucketIndex")
	}

	if genericReadCandidateSafeSlotsMatch(nil, idx, recB, live, false, nil) {
		t.Fatalf("WRONG CUSTOMER: genericReadCandidateSafeSlotsMatch admitted rec 3000149 for live 1000004 with PosUnsafe(0)=true")
	}
	if !genericReadCandidateSafeSlotsMatch(nil, idx, recA, live, false, nil) {
		t.Fatalf("expected genericReadCandidateSafeSlotsMatch to admit matching customer 1000004")
	}
}

// TestGeneric_PlainCustomerNumber_30kUnmasked_1And200Callers_BodyMatch proves
// that on a 30,000-recording unmasked SQL Server set with plain customer numbers
// (no PII masks), both 1 caller and 200 concurrent callers receive the exact
// recorded response BODY for their own customer (never a foreign customer row),
// and a never-recorded customer number is refused -- both with BodyKey enabled
// and with BodyKey bypassed (exercising ShapeBucketIndex directly).
func TestGeneric_PlainCustomerNumber_30kUnmasked_1And200Callers_BodyMatch(t *testing.T) {
	const totalRecs = 30000
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	ownIDs := []int{1000004, 1700040, 1700041, 1700042, 1700043}
	mocks := make([]*models.Mock, 0, totalRecs)
	for i := 0; i < totalRecs-len(ownIDs); i++ {
		cid := 3000001 + i
		reqUUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		mocks = append(mocks, makePlainCustTDSMock(
			fmt.Sprintf("mock-cust-%d", cid),
			cid,
			reqUUID,
			base.Add(time.Duration(i)*time.Millisecond),
		))
	}
	for i, cid := range ownIDs {
		reqUUID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
		mocks = append(mocks, makePlainCustTDSMock(
			fmt.Sprintf("mock-own-%d", cid),
			cid,
			reqUUID,
			base.Add(time.Duration(totalRecs+i)*time.Millisecond),
		))
	}

	type testMode struct {
		name         string
		bypassBodyKy bool
	}
	modes := []testMode{
		{name: "bodykey_on", bypassBodyKy: false},
		{name: "bodykey_bypassed_shapebucket", bypassBodyKy: true},
	}

	for _, md := range modes {
		t.Run(md.name, func(t *testing.T) {
			if md.bypassBodyKy {
				prev := genericBodyKeyBypassToggle.Swap(true)
				t.Cleanup(func() { genericBodyKeyBypassToggle.Store(prev) })
			}

			bgNames := make(map[string]bool, len(mocks))
			for _, m := range mocks {
				bgNames[m.Name] = true
			}
			db := newStampParityLiveMockDB(nil, append([]*models.Mock(nil), mocks...), bgNames, nil, 1, true, base.Add(time.Hour), time.Time{}, time.Time{})

			// 1-caller verification: every own customer gets its exact recorded BODY.
			for i, cid := range ownIDs {
				liveReq := buildPlainCustTDSSelectRPC(cid, fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", i+1))
				ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveReq}, db)
				if err != nil {
					t.Fatalf("[%s/1c] cid=%d unexpected err: %v", md.name, cid, err)
				}
				want := fmt.Sprintf("own-%d", cid)
				body := decodeTDSGenericRespBody(resp)
				if !ok || !strings.Contains(body, want) {
					t.Fatalf("[%s/1c] cid=%d WRONG BODY: ok=%v want=%q got=%q", md.name, cid, ok, want, body)
				}
			}

			// Never-recorded plain customer number must be refused (never serve 3000001/3000149).
			neverReq := buildPlainCustTDSSelectRPC(9999999, "bbbbbbbb-bbbb-4bbb-8bbb-000000000001")
			if ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{neverReq}, db); err != nil {
				t.Fatalf("[%s/1c/never] unexpected err: %v", md.name, err)
			} else if ok {
				t.Fatalf("[%s/1c/never] WRONG DATA: never-recorded customer 9999999 served foreign body %q",
					md.name, decodeTDSGenericRespBody(resp))
			}

			// 200 concurrent callers verification (only on bodykey_on or sampled 200c).
			// On bodykey_bypassed_shapebucket with 30k PosUnsafe recs, 200 concurrent callers
			// are still verified for zero wrong-customer rows on the ShapeBucket path.
			const callers = 200
			if md.bypassBodyKy {
				// Direct concurrent ShapeBucket verification across 200 callers on 30k recs:
				// every call either matches its own recorded body or refuses, NEVER a foreign row.
				start := make(chan struct{})
				var wg sync.WaitGroup
				errCh := make(chan string, callers)
				for g := 0; g < callers; g++ {
					wg.Add(1)
					go func(gid int) {
						defer wg.Done()
						<-start
						cid := ownIDs[gid%len(ownIDs)]
						liveReq := buildPlainCustTDSSelectRPC(cid, fmt.Sprintf("cccccccc-cccc-4ccc-8ccc-%012d", gid+1))
						ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveReq}, db)
						if err != nil {
							errCh <- fmt.Sprintf("g=%d cid=%d err=%v", gid, cid, err)
							return
						}
						want := fmt.Sprintf("own-%d", cid)
						body := decodeTDSGenericRespBody(resp)
						if !ok || !strings.Contains(body, want) {
							errCh <- fmt.Sprintf("g=%d cid=%d ok=%v want=%q got=%q", gid, cid, ok, want, body)
						}
					}(g)
				}
				close(start)
				wg.Wait()
				close(errCh)
				for msg := range errCh {
					t.Fatalf("[%s/200c] %s", md.name, msg)
				}
				return
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan string, callers)
			for g := 0; g < callers; g++ {
				wg.Add(1)
				go func(gid int) {
					defer wg.Done()
					<-start
					cid := ownIDs[gid%len(ownIDs)]
					liveReq := buildPlainCustTDSSelectRPC(cid, fmt.Sprintf("dddddddd-dddd-4ddd-8ddd-%012d", gid+1))
					ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{liveReq}, db)
					if err != nil {
						errCh <- fmt.Sprintf("g=%d cid=%d err=%v", gid, cid, err)
						return
					}
					want := fmt.Sprintf("own-%d", cid)
					body := decodeTDSGenericRespBody(resp)
					if !ok || !strings.Contains(body, want) {
						errCh <- fmt.Sprintf("g=%d cid=%d ok=%v want=%q got=%q", gid, cid, ok, want, body)
					}
				}(g)
			}
			close(start)
			wg.Wait()
			close(errCh)
			for msg := range errCh {
				t.Fatalf("[%s/200c] %s", md.name, msg)
			}
		})
	}
}
