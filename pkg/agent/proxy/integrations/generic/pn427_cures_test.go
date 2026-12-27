package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkTCPMemPayload(nonceSeed byte, id uint32, bodyLen int) []byte {
	buf := make([]byte, 20+bodyLen)
	buf[0] = 0xFE
	for i := 1; i < 16; i++ {
		buf[i] = nonceSeed ^ byte(i*17)
	}
	binary.BigEndian.PutUint32(buf[16:20], uint32(bodyLen))
	x := id*2654435761 + 1
	for i := 0; i < bodyLen; i++ {
		x = x*1664525 + 1013904223
		buf[20+i] = byte(x >> 24)
	}
	return buf
}

func splitChunks(b []byte, chunkSize int) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		n := min(len(b), chunkSize)
		out = append(out, b[:n])
		b = b[n:]
	}
	return out
}

func mkTCPMemSessionMock(name string, req, resp []byte, at time.Time) *models.Mock {
	reqChunks := splitChunks(req, 32*1024)
	reqs := make([]models.Payload, 0, len(reqChunks))
	for _, c := range reqChunks {
		reqs = append(reqs, models.Payload{
			Origin: models.FromClient,
			Message: []models.OutputBinary{{
				Type: "binary",
				Data: base64.StdEncoding.EncodeToString(c),
			}},
		})
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			GenericRequests: reqs,
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(resp),
				}},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: false,
			Lifetime:   models.LifetimeSession,
		},
	}
}

// TestGeneric_HeldOpenTest_PerTestWorkerMock_PauseGuard proves that when a
// test view stays open while between-test worker-scope per-test recordings
// (IsFiltered == true && InBackground == true) are staged, Generic classifies
// them as background (not ownAll/filteredMocks) and routes writes through the
// shared open-test outside-pause guard. Pause 2 calls answer only from Pause 2
// (never stealing Pause 1's unused recording) and extra calls are refused.
func TestGeneric_HeldOpenTest_PerTestWorkerMock_PauseGuard(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(5 * time.Second), End: base.Add(6 * time.Second)},
		{TestCase: "test-3", Start: base.Add(9 * time.Second), End: base.Add(10 * time.Second)},
	}

	// Pause 1 (between test-1 and test-2) has 2 UNUSED per-test worker mocks.
	// Pause 2 (between test-2 and test-3) has 2 per-test worker mocks.
	// Each returns an OUTPUT INSERTED.n row payload (distinct responses so
	// AnswersHasData == true).
	sqlWrite := "INSERT INTO v_more_num(worker, trace) OUTPUT INSERTED.n VALUES (@p1, @p2)"
	mkRowResp := func(tag string) []byte {
		return append([]byte{0x04, 0x01, 0x00, 0x18, 0x00, 0x33, 0x01, 0x00, 0x81, 0x01, 0x00, 0xD1}, []byte(tag)...)
	}

	p1a := mkFinalReviewBinMock("p1-num-1", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "11111111-1111-4111-8111-000000000001"), mkRowResp("row-p1-1"), base.Add(3*time.Second), models.LifetimePerTest)
	p1b := mkFinalReviewBinMock("p1-num-2", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "22222222-2222-4222-8222-000000000002"), mkRowResp("row-p1-2"), base.Add(3500*time.Millisecond), models.LifetimePerTest)
	p2a := mkFinalReviewBinMock("p2-num-1", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "33333333-3333-4333-8333-000000000003"), mkRowResp("row-p2-1"), base.Add(7*time.Second), models.LifetimePerTest)
	p2b := mkFinalReviewBinMock("p2-num-2", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "44444444-4444-4444-8444-000000000004"), mkRowResp("row-p2-2"), base.Add(7500*time.Millisecond), models.LifetimePerTest)
	t2Own := mkFinalReviewBinMock("t2-own-1", mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "2", ""), []byte("own-2"), base.Add(5500*time.Millisecond), models.LifetimePerTest)

	for _, m := range []*models.Mock{p1a, p1b, p2a, p2b, t2Own} {
		m.TestModeInfo.IsFiltered = true
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t2Own}, []*models.Mock{p1a, p1b, p2a, p2b}, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactWorker([]string{p1a.Name, p1b.Name, p2a.Name, p2b.Name})
	// Simulate runner held with test-2 still open while Pause 2 calls arrive.
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	// Call 1 in Pause 2 (with test-2 held open): MUST NOT steal Pause 1's
	// unused recording (p1-num-1/p1-num-2). Because Pause 1 still has unused
	// recordings when Pause 2 starts, DecideInOpenTestOutsideChangedCall
	// refuses it -- NEVER answering with Pause 1's row!
	ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "aaaaaaaa-aaaa-4aaa-8aaa-000000000001")}, mm)
	if err1 != nil {
		t.Fatalf("pause 2 call 1 unexpected err: %v", err1)
	}
	if ok1 {
		t.Fatalf("held open-test pause write MUST be refused by DecideInOpenTestOutsideChangedCall (never stealing earlier pause via ownAll), got %q", decodeGenericRespData(t, resp1))
	}

	// Second check: even when Pause 1 was already consumed normally and ONLY
	// Pause 2's perTest worker mocks remain unused while test-2 is held open,
	// a changed data-carrying write with a new UUID arriving while test-2 is
	// open MUST go through DecideInOpenTestOutsideChangedCall (refused, never
	// bypassing the pause guard via ownAll / filteredMocks).
	mm2 := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm2.Close)
	mm2.SetExactMatching(true)
	mm2.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Hour), true })
	mm2.SeedRecordedWindows(windows)
	p1a2 := mkFinalReviewBinMock("p1-num-1", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "11111111-1111-4111-8111-000000000001"), mkRowResp("row-p1-1"), base.Add(3*time.Second), models.LifetimePerTest)
	p1b2 := mkFinalReviewBinMock("p1-num-2", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "22222222-2222-4222-8222-000000000002"), mkRowResp("row-p1-2"), base.Add(3500*time.Millisecond), models.LifetimePerTest)
	p2a2 := mkFinalReviewBinMock("p2-num-1", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "33333333-3333-4333-8333-000000000003"), mkRowResp("row-p2-1"), base.Add(7*time.Second), models.LifetimePerTest)
	p2b2 := mkFinalReviewBinMock("p2-num-2", mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "44444444-4444-4444-8444-000000000004"), mkRowResp("row-p2-2"), base.Add(7500*time.Millisecond), models.LifetimePerTest)
	t1Own2 := mkFinalReviewBinMock("t1-own-1", mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "1", ""), []byte("own-1"), base.Add(1500*time.Millisecond), models.LifetimePerTest)
	t2Own2 := mkFinalReviewBinMock("t2-own-1", mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "2", ""), []byte("own-2"), base.Add(5500*time.Millisecond), models.LifetimePerTest)
	for _, m := range []*models.Mock{p1a2, p1b2, p2a2, p2b2, t1Own2, t2Own2} {
		m.TestModeInfo.IsFiltered = true
	}
	mm2.SetMocksWithWindow([]*models.Mock{t1Own2, t2Own2}, []*models.Mock{p1a2, p1b2, p2a2, p2b2}, models.BaseTime, base.Add(time.Hour))
	mm2.ServeExactWorker([]string{p1a2.Name, p1b2.Name, p2a2.Name, p2b2.Name})
	// Consume Pause 1 normally in Pause 1.
	mm2.ServeExactTest("test-1", []*models.Mock{t1Own2})
	mm2.ServeExactPool("after-test-1", []string{p1a2.Name, p1b2.Name, p2a2.Name, p2b2.Name})
	for i, uid := range []string{"bbbbbbbb-1111-4111-8111-000000000001", "bbbbbbbb-2222-4222-8222-000000000002"} {
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", uid)}, mm2)
		if err != nil || !ok {
			t.Fatalf("pause 1 consume %d failed: ok=%v err=%v", i+1, ok, err)
		}
	}
	// Now test-2 opens and stays HELD open while a changed UUID write arrives.
	mm2.ServeExactTest("test-2", []*models.Mock{t2Own2})
	okA, respA, errA := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "cccccccc-1111-4111-8111-000000000001")}, mm2)
	if errA != nil {
		t.Fatalf("held open-test write unexpected err: %v", errA)
	}
	if okA {
		t.Fatalf("held open-test data-carrying UUID write MUST be refused (not served via ownAll), got %q", decodeGenericRespData(t, respA))
	}
	// And once test-2 closes into Pause 2 (ServeExactPool("after-test-2")),
	// Pause 2's recordings p2-num-1 & p2-num-2 are STILL UNUSED and answer cleanly!
	mm2.ServeExactPool("after-test-2", []string{p1a2.Name, p1b2.Name, p2a2.Name, p2b2.Name})
	okP1, respP1, errP1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "dddddddd-1111-4111-8111-000000000001")}, mm2)
	if errP1 != nil || !okP1 || decodeGenericRespData(t, respP1) != string(mkRowResp("row-p2-1")) {
		t.Fatalf("pause 2 call 1 after test-2 closed want row-p2-1, got ok=%v err=%v resp=%q", okP1, errP1, decodeGenericRespData(t, respP1))
	}
	okP2, respP2, errP2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "dddddddd-2222-4222-8222-000000000002")}, mm2)
	if errP2 != nil || !okP2 || decodeGenericRespData(t, respP2) != string(mkRowResp("row-p2-2")) {
		t.Fatalf("pause 2 call 2 after test-2 closed want row-p2-2, got ok=%v err=%v resp=%q", okP2, errP2, decodeGenericRespData(t, respP2))
	}
	okP3, respP3, errP3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlWrite, "num", "dddddddd-3333-4333-8333-000000000003")}, mm2)
	if errP3 != nil || okP3 {
		t.Fatalf("pause 2 extra call 3 must be refused, got ok=%v err=%v resp=%q", okP3, errP3, decodeGenericRespData(t, respP3))
	}
}

// TestGeneric_OpenTest_UnownedSessionMock_TCPMemFuzzy proves that in a test
// set without mappings.yaml (ownedMocks == 0, poolMocks == 0), an unused
// LifetimeSession (!IsFiltered, !InBackground) opaque 1 MiB TCP recording
// recorded inside the currently open test's window answers that test when the
// live nonce changes, while strictly refusing another test's session recording
// and refusing reuse after consumption.
func TestGeneric_OpenTest_UnownedSessionMock_TCPMemFuzzy(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 9, 9, 50, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "get-health-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "get-tcp-by-id-1", Start: base.Add(3 * time.Second), End: base.Add(5 * time.Second)},
		{TestCase: "get-tcp-by-id-2", Start: base.Add(6 * time.Second), End: base.Add(8 * time.Second)},
	}

	const payloadSize = 1024 * 1024
	m0 := mkTCPMemSessionMock("mock-0", mkTCPMemPayload(0x11, 1, payloadSize), []byte("resp-tcp-1"), base.Add(4*time.Second))
	m1 := mkTCPMemSessionMock("mock-1", mkTCPMemPayload(0x22, 2, payloadSize), []byte("resp-tcp-2"), base.Add(7*time.Second))

	t.Run("matches_open_test_session_mock_only", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(nil, []*models.Mock{m0, m1}, models.BaseTime, base.Add(time.Hour))

		// get-tcp-by-id-1 with ownedMocks == nil (no mappings.yaml).
		mm.ServeExactTest("get-tcp-by-id-1", nil)
		live1 := splitChunks(mkTCPMemPayload(0xAA, 1, payloadSize), 32*1024)
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, live1, mm)
		if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "resp-tcp-1" {
			t.Fatalf("get-tcp-by-id-1 want resp-tcp-1, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
		}

		// get-tcp-by-id-2 with ownedMocks == nil.
		mm.ServeExactTest("get-tcp-by-id-2", nil)
		live2 := splitChunks(mkTCPMemPayload(0xBB, 2, payloadSize), 32*1024)
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, live2, mm)
		if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != "resp-tcp-2" {
			t.Fatalf("get-tcp-by-id-2 want resp-tcp-2, got ok=%v err=%v resp=%q", ok2, err2, decodeGenericRespData(t, resp2))
		}
	})

	t.Run("refuses_other_test_session_mock", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SeedRecordedWindows(windows)
		// Stage ONLY mock-1 (recorded in get-tcp-by-id-2) while get-tcp-by-id-1 is open.
		mm.SetMocksWithWindow(nil, []*models.Mock{m1}, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactTest("get-tcp-by-id-1", nil)

		liveCross := splitChunks(mkTCPMemPayload(0xCC, 2, payloadSize), 32*1024)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, liveCross, mm)
		if err != nil {
			t.Fatalf("cross-test call unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("cross-test session mock must be refused, got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("refuses_used_unowned_session_mock", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SeedRecordedWindows(windows)
		m0Copy := mkTCPMemSessionMock("mock-0", mkTCPMemPayload(0x11, 1, payloadSize), []byte("resp-tcp-1"), base.Add(4*time.Second))
		mm.SetMocksWithWindow(nil, []*models.Mock{m0Copy}, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactTest("get-tcp-by-id-1", nil)

		live1 := splitChunks(mkTCPMemPayload(0xDD, 1, payloadSize), 32*1024)
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, live1, mm)
		if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != "resp-tcp-1" {
			t.Fatalf("first call want resp-tcp-1, got ok=%v err=%v resp=%q", ok1, err1, decodeGenericRespData(t, resp1))
		}
		// Mark mock-0 used via keeping door (simulating repeat call after consume).
		mm.MarkMockAsUsed(*m0Copy)
		live2 := splitChunks(mkTCPMemPayload(0xEE, 1, payloadSize), 32*1024)
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, live2, mm)
		if err2 != nil {
			t.Fatalf("second call unexpected err: %v", err2)
		}
		if ok2 {
			t.Fatalf("used unowned session mock must be refused on changed call, got %q", decodeGenericRespData(t, resp2))
		}
	})
}
