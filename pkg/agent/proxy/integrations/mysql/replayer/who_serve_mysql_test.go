package replayer_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeMySQLWhoWriteMock(
	name string,
	isQuery bool,
	emailVal string,
	reqID string,
	respInfo string,
	lastInsertID uint64,
	standin string,
	piiMeta map[string]string,
	ts time.Time,
	lifetime models.Lifetime,
) *models.Mock {
	var reqPkt mysql.Request
	if isQuery {
		q := fmt.Sprintf("INSERT INTO orders (email, request_id) VALUES ('%s', '%s')", emailVal, reqID)
		reqPkt = mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
				},
				Message: &mysql.QueryPacket{Query: q},
			},
		}
	} else {
		q := "INSERT INTO orders (email, request_id) VALUES (?, ?)"
		reqPkt = mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: emailVal},
						{Type: uint16(mysql.FieldTypeString), Value: reqID},
					},
				},
				Meta: map[string]string{"query": q},
			},
		}
	}
	md := map[string]string{
		"database": "shop",
		"username": "app",
	}
	for k, v := range piiMeta {
		md[k] = v
	}
	var noise []string
	if standin != "" {
		noise = []string{"^" + regexp.QuoteMeta(standin) + "$"}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata:      md,
			MySQLRequests: []mysql.Request{reqPkt},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
						Type:   "OK",
					},
					Message: &mysql.OKPacket{
						AffectedRows: 1,
						LastInsertID: lastInsertID,
						Info:         respInfo,
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        lifetime,
			LifetimeDerived: true,
		},
	}
}

func makeMySQLWhoLiveReq(isQuery bool, emailVal, reqID string) (mysql.Request, *wire.DecodeContext) {
	dc := &wire.DecodeContext{
		Database:           "shop",
		Username:           "app",
		StmtIDToQuery:      map[uint32]string{},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
	}
	if isQuery {
		q := fmt.Sprintf("INSERT INTO orders (email, request_id) VALUES ('%s', '%s')", emailVal, reqID)
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
				},
				Message: &mysql.QueryPacket{Query: q},
			},
		}, dc
	}
	q := "INSERT INTO orders (email, request_id) VALUES (?, ?)"
	dc.StmtIDToQuery[1] = q
	dc.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 2}
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
			},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				ParameterCount:    2,
				NullBitmap:        []byte{0},
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: emailVal},
					{Type: uint16(mysql.FieldTypeString), Value: reqID},
				},
			},
			Meta: map[string]string{"query": q},
		},
	}, dc
}

func TestMySQL_WhoServe_MaskedEmail_RemaskBAndC_EqualFirst_And_200Concurrent(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	var activeKey atomic.Int32
	activeKey.Store(1)
	mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, val string) (string, bool) {
		if m == nil || activeKey.Load() != 1 {
			return "", false
		}
		if !strings.HasPrefix(m.Spec.Metadata[mocknoise.PIIMetadataKey], "v1:") {
			return "", false
		}
		if kind == "email" {
			if strings.HasPrefix(val, "real-") && strings.HasSuffix(val, "@shop.test") {
				id := strings.TrimSuffix(strings.TrimPrefix(val, "real-"), "@shop.test")
				return "fake-" + id + "@example.invalid", true
			}
			return "fake-other-" + val, true
		}
		return "", false
	})
	t.Cleanup(func() { mocknoise.RegisterMaskedValueRemasker(nil) })

	for _, isQuery := range []bool{true, false} {
		form := "COM_STMT_EXECUTE"
		if isQuery {
			form = "COM_QUERY"
		}
		t.Run(form+"/remask_b_200_concurrent_zero_stranger_serve", func(t *testing.T) {
			const nRecs = 100
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			names := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				standin := fmt.Sprintf("fake-%03d@example.invalid", i)
				reqID := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
				nm := fmt.Sprintf("mysql-who-%s-%03d", form, i)
				piiMeta := map[string]string{
					mocknoise.PIIMetadataKey:       fmt.Sprintf("v1:mac%020d", i),
					mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
					mocknoise.PIINoiseMetadataKey:  "1",
				}
				m := makeMySQLWhoWriteMock(nm, isQuery, standin, reqID, fmt.Sprintf("cust-%03d", i), 0, standin, piiMeta, base.Add(3*time.Minute+time.Duration(i+1)*time.Millisecond), models.LifetimeSession)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				names = append(names, nm)
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 16<<20, names, true, base.Add(time.Minute), zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base.Add(time.Minute))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Minute)},
			})
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeAll(visit)
			})
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
			mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
			mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
			mm.ServeExactWorker(names)
			mm.ServeExactTest("t1", nil)
			mm.ReleaseExactTest("t1", base.Add(2*time.Minute))
			mm.ServeExactPool("gap1", names)

			var (
				servedRight atomic.Int64
				refusedOK   atomic.Int64
				wrong       atomic.Int64
			)
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(nRecs * 2)
			for i := 0; i < nRecs*2; i++ {
				idx := i
				go func() {
					defer wg.Done()
					<-start
					if idx < nRecs {
						liveEmail := fmt.Sprintf("real-%03d@shop.test", idx)
						reqID := fmt.Sprintf("11111111-2222-4333-8444-%012d", idx+1)
						req, dc := makeMySQLWhoLiveReq(isQuery, liveEmail, reqID)
						resp, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dc)
						if err != nil || !ok || resp == nil {
							wrong.Add(1)
							return
						}
						okPkt, _ := resp.Message.(*mysql.OKPacket)
						want := fmt.Sprintf("cust-%03d", idx)
						if okPkt != nil && okPkt.Info == want {
							servedRight.Add(1)
						} else {
							wrong.Add(1)
						}
						return
					}
					stranger := fmt.Sprintf("stranger-%03d@unknown.test", idx)
					reqID := fmt.Sprintf("99999999-8888-4777-8666-%012d", idx+1)
					req, dc := makeMySQLWhoLiveReq(isQuery, stranger, reqID)
					resp, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dc)
					if err == nil && !ok && resp == nil {
						refusedOK.Add(1)
					} else {
						wrong.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			if servedRight.Load() != nRecs || refusedOK.Load() != nRecs || wrong.Load() != 0 {
				t.Fatalf("form=%s 200-caller WhoServe mismatch: servedRight=%d/%d refusedOK=%d/%d wrong=%d",
					form, servedRight.Load(), nRecs, refusedOK.Load(), nRecs, wrong.Load())
			}
		})

		t.Run(form+"/equal_first_and_remask_c", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "t1", Start: base.Add(10 * time.Second), End: base.Add(30 * time.Second)},
			})
			piiA := map[string]string{
				mocknoise.PIIMetadataKey:       "v1:mac00000000000000000001",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
				mocknoise.PIINoiseMetadataKey:  "1",
			}
			piiB := map[string]string{
				mocknoise.PIIMetadataKey:       "v1:mac00000000000000000002",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
				mocknoise.PIINoiseMetadataKey:  "1",
			}
			mA := makeMySQLWhoWriteMock("m-a", isQuery, "real-001@shop.test", "aaaaaaaa-bbbb-4ccc-8ddd-000000000001", "ans-a", 1, "", piiA, base.Add(15*time.Second), models.LifetimePerTest)
			mB := makeMySQLWhoWriteMock("m-b", isQuery, "real-002@shop.test", "aaaaaaaa-bbbb-4ccc-8ddd-000000000002", "ans-b", 2, "", piiB, base.Add(16*time.Second), models.LifetimePerTest)
			own := []*models.Mock{mA, mB}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range own {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(own, nil, base.Add(10*time.Second), base.Add(30*time.Second))
			mm.ServeExactTest("t1", own)

			// Rule (a) Equal-first: B arrives before A and wins its own exact mock.
			reqB, dcB := makeMySQLWhoLiveReq(isQuery, "real-002@shop.test", "aaaaaaaa-bbbb-4ccc-8ddd-000000000002")
			respB, okB, _, errB := replayer.MatchForTest(context.Background(), zap.NewNop(), reqB, mm, dcB)
			if errB != nil || !okB || respB == nil {
				t.Fatalf("form=%s equal-first B failed: ok=%v err=%v", form, okB, errB)
			}
			if okPkt, _ := respB.Message.(*mysql.OKPacket); okPkt == nil || okPkt.Info != "ans-b" {
				t.Fatalf("form=%s equal-first B got wrong answer: %#v", form, respB.Message)
			}

			// Rule (c) remask(rec) == live: A recorded clear "real-001@shop.test", replay sends masked "fake-001@example.invalid".
			reqA, dcA := makeMySQLWhoLiveReq(isQuery, "fake-001@example.invalid", "aaaaaaaa-bbbb-4ccc-8ddd-000000000001")
			respA, okA, _, errA := replayer.MatchForTest(context.Background(), zap.NewNop(), reqA, mm, dcA)
			if errA != nil || !okA || respA == nil {
				t.Fatalf("form=%s remask Rule (c) A failed: ok=%v err=%v", form, okA, errA)
			}
			if okPkt, _ := respA.Message.(*mysql.OKPacket); okPkt == nil || okPkt.Info != "ans-a" {
				t.Fatalf("form=%s remask Rule (c) A got wrong answer: %#v", form, respA.Message)
			}
		})
	}
}

func TestMySQL_StartServe_AppStart_KeyedLookupAndWHOAgreement(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for _, isQuery := range []bool{true, false} {
		form := "COM_STMT_EXECUTE"
		if isQuery {
			form = "COM_QUERY"
		}
		t.Run(form, func(t *testing.T) {
			const nRecs = 50
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			names := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				email := fmt.Sprintf("boot-%03d@start.test", i)
				reqID := fmt.Sprintf("22222222-3333-4444-8555-%012d", i+1)
				nm := fmt.Sprintf("mysql-start-%s-%03d", form, i)
				m := makeMySQLWhoWriteMock(nm, isQuery, email, reqID, fmt.Sprintf("boot-ok-%03d", i), uint64(i+1), "", nil, base.Add(time.Duration(i+1)*time.Millisecond), models.LifetimeSession)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				names = append(names, nm)
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 16<<20, names, true, base.Add(time.Minute), zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base.Add(time.Minute))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Minute)},
			})
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeAll(visit)
			})
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
			mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
			mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
			mm.ServeExactPool(models.PoolKeyNone, names)

			var (
				okCnt atomic.Int64
				bad   atomic.Int64
			)
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(nRecs)
			for i := 0; i < nRecs; i++ {
				idx := i
				go func() {
					defer wg.Done()
					<-start
					email := fmt.Sprintf("boot-%03d@start.test", idx)
					reqID := fmt.Sprintf("22222222-3333-4444-8555-%012d", idx+1)
					req, dc := makeMySQLWhoLiveReq(isQuery, email, reqID)
					resp, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						bad.Add(1)
						return
					}
					okPkt, _ := resp.Message.(*mysql.OKPacket)
					if okPkt != nil && okPkt.Info == fmt.Sprintf("boot-ok-%03d", idx) {
						okCnt.Add(1)
					} else {
						bad.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			if okCnt.Load() != nRecs || bad.Load() != 0 {
				t.Fatalf("form=%s StartServe mismatch: ok=%d/%d bad=%d", form, okCnt.Load(), nRecs, bad.Load())
			}
		})
	}
}
