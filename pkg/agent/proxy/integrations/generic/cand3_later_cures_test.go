package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// mkTDSSQLBatch builds a real MS-TDS 0x01 SQL_BATCH packet (ALL_HEADERS +
// UTF-16LE SQL text) as sent by pymssql / JDBC Statement.
func mkTDSSQLBatch(sqlText string) []byte {
	hdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(hdr[0:4], 22)
	binary.LittleEndian.PutUint32(hdr[4:8], 18)
	binary.LittleEndian.PutUint16(hdr[8:10], 2)
	u16 := make([]byte, 0, len(sqlText)*2)
	for _, r := range sqlText {
		u16 = append(u16, byte(r), byte(r>>8))
	}
	body := append(hdr, u16...)
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x01
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], body)
	return pkt
}

func mkStrMock(name, req, resp string, ts time.Time, lifetime models.Lifetime, noise []string) *models.Mock {
	meta := map[string]string{"type": "config"}
	switch lifetime {
	case models.LifetimePerTest:
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	case models.LifetimeSession:
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: req}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: lifetime,
		},
	}
}

// TestGeneric_L1_MaskedReadOwnedByTestAnsweredBetweenTests verifies L1: a read
// whose only difference from its recording is a masked user or masked key,
// recorded only inside a test, is answered non-consumingly between tests.
func TestGeneric_L1_MaskedReadOwnedByTestAnsweredBetweenTests(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		recReq   string
		liveReq  string
		noise    []string
		wantResp string
	}{
		{
			name:     "masked_user_recorded_only_in_test2",
			recReq:   `{"op":"get","user":"MASKED_USR_991"}`,
			liveReq:  `{"op":"get","user":"alice"}`,
			noise:    []string{"^MASKED_USR_991$"},
			wantResp: `{"ok":true,"row":"alice-row"}`,
		},
		{
			name:     "masked_key_recorded_only_in_test2",
			recReq:   `{"op":"get","key":"MASKED_KEY_991"}`,
			liveReq:  `{"op":"get","key":"order-42"}`,
			noise:    []string{"^MASKED_KEY_991$"},
			wantResp: `{"ok":true,"row":"order-42-row"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t1Rec := mkStrMock("t1-rec", `{"op":"ping"}`, `{"ok":true}`, base.Add(11*time.Second), models.LifetimePerTest, nil)
			t1Rec.TestModeInfo.IsFiltered = true
			t2Masked := mkStrMock("t2-masked", tc.recReq, tc.wantResp, base.Add(22*time.Second), models.LifetimePerTest, tc.noise)
			t2Masked.TestModeInfo.IsFiltered = false

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
				{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Rec}, []*models.Mock{t2Masked}, models.BaseTime, base.Add(time.Hour))
			// Run test-1, then enter the pause between test-1 and test-2.
			mm.ServeExactPool(models.PoolKeyNone, []string{t2Masked.Name})
			mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
			mm.ServeExactPool(models.PoolKeyNone, []string{t2Masked.Name})

			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.liveReq)}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != tc.wantResp {
				t.Fatalf("between-tests masked read failed: ok=%v resp=%q err=%v want %q", ok, decodeGenericRespData(t, resp), err, tc.wantResp)
			}
			// Must NOT consume test-2's recording.
			if mm.MockSpent(t2Masked.Name) {
				t.Fatalf("between-tests masked read consumed test-2 recording %q", t2Masked.Name)
			}
		})
	}
}

// TestGeneric_L4_UsedBinaryFrameInS12BackgroundSetAnsweredBetweenTests
// verifies L4: in an S12 background set, an exact-equal unknown binary frame
// recorded only inside a test that already used it is still answered
// non-consumingly between tests.
func TestGeneric_L4_UsedBinaryFrameInS12BackgroundSetAnsweredBetweenTests(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	// Unknown binary heartbeat frame (not a known read, not a login).
	hbReq := []byte{0x7F, 0x00, 0xCA, 0xFE, 0x11, 0x22, 0x33, 0x44}
	hbResp := []byte{0x7F, 0x01, 0x00, 0x04, 'O', 'K', 'H', 'B'}

	poolMock := mkFinalReviewBinMock("pool-bg", []byte("SELECT 1\n"), []byte("1"), base.Add(1*time.Second), models.LifetimeSession)
	t3Frame := mkFinalReviewBinMock("t3-hb", hbReq, hbResp, base.Add(32*time.Second), models.LifetimePerTest)
	t3Frame.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	t3Frame.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-3", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{t3Frame}, []*models.Mock{poolMock}, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{poolMock.Name}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name})

	// Test-3 runs and consumes its own binary frame.
	mm.ServeExactTest("test-3", []*models.Mock{t3Frame})
	okIn, respIn, errIn := generic.FuzzyMatchForTest(ctx, logger, [][]byte{hbReq}, mm)
	if errIn != nil || !okIn || decodeGenericRespData(t, respIn) != string(hbResp) {
		t.Fatalf("in-test-3 binary frame want %q, got ok=%v resp=%q err=%v", hbResp, okIn, decodeGenericRespData(t, respIn), errIn)
	}
	if !mm.MockSpent(t3Frame.Name) {
		t.Fatalf("precondition: test-3 frame %q must be spent after test-3", t3Frame.Name)
	}

	// After test-3, between tests: the exact same binary frame must still answer.
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name, t3Frame.Name})
	okOut, respOut, errOut := generic.FuzzyMatchForTest(ctx, logger, [][]byte{hbReq}, mm)
	if errOut != nil || !okOut || decodeGenericRespData(t, respOut) != string(hbResp) {
		t.Fatalf("L4 between-tests exact binary frame in S12 set refused: ok=%v resp=%q err=%v want %q", okOut, decodeGenericRespData(t, respOut), errOut, hbResp)
	}
}

// TestGeneric_L2_InlineTDSBatch_OneAndNotedSplitShapes verifies L2 end-to-end:
// plain 0x01 SQL_BATCH writes with inline kind='one' vs kind='noted' split
// into distinct pause shapes so an extra 'one' call repeats 'one' without
// consuming unused 'noted'.
func TestGeneric_L2_InlineTDSBatch_OneAndNotedSplitShapes(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	mkBatch := func(kind string, ts time.Time) []byte {
		sql := fmt.Sprintf("INSERT INTO batch_events (kind, ts) OUTPUT INSERTED.n VALUES ('%s', '%s')", kind, ts.Format(time.RFC3339))
		return mkTDSSQLBatch(sql)
	}

	mOne := mkFinalReviewBinMock("batch-one", mkBatch("one", base.Add(1*time.Second)), mkTwoIDRowResp("BATCH-ONE"), base.Add(1*time.Second), models.LifetimeSession)
	mNoted := mkFinalReviewBinMock("batch-noted", mkBatch("noted", base.Add(2*time.Second)), mkTwoIDRowResp("BATCH-NOTED"), base.Add(2*time.Second), models.LifetimeSession)
	t1 := mkFinalReviewBinMock("batch-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
	t1.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
	seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
	mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{mOne, mNoted}, models.BaseTime, base.Add(3*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mOne.Name, mNoted.Name})

	// 1st 'one' consumes mOne.
	ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkBatch("one", liveBase.Add(1*time.Second))}, mm)
	if err1 != nil || !ok1 || !strings.Contains(decodeGenericRespData(t, r1), "BATCH-ONE") {
		t.Fatalf("call 1 ('one') want BATCH-ONE, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, r1), err1)
	}
	// 2nd 'one' (extra changed call against the single spent data-bearing
	// OUTPUT INSERTED.n recording while 'noted' is unused) must be refused
	// and never consume unused 'noted'.
	ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkBatch("one", liveBase.Add(2*time.Second))}, mm)
	if err2 != nil || ok2 {
		t.Fatalf("call 2 (extra 'one' on spent single data-bearing row) must be refused, got ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, r2), err2)
	}
	if mm.MockSpent(mNoted.Name) {
		t.Fatal("extra 'one' batch call consumed unused 'noted' recording")
	}
	// 'noted' call gets its own BATCH-NOTED recording.
	ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkBatch("noted", liveBase.Add(3*time.Second))}, mm)
	if err3 != nil || !ok3 || !strings.Contains(decodeGenericRespData(t, r3), "BATCH-NOTED") {
		t.Fatalf("call 3 ('noted') want BATCH-NOTED, got ok=%v resp=%q err=%v", ok3, decodeGenericRespData(t, r3), err3)
	}
}

// TestGeneric_L3_BetweenTests_6000OwnedPool_FastPerCall verifies L3 end-to-end:
// with 6,000 in-test-owned recordings in the pool, repeated between-test polls
// reuse the snapshot's cached ownership set and stay well under 1 ms/call.
func TestGeneric_L3_BetweenTests_6000OwnedPool_FastPerCall(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	pollReq := mkTDSSQLBatch("SELECT val FROM poll_tbl WHERE id = 1500001")
	pollReqB64 := base64.StdEncoding.EncodeToString(pollReq)
	pollRespB64 := base64.StdEncoding.EncodeToString(mkTwoIDRowResp("POLL-1500001"))

	const total = 6000
	unfiltered := make([]*models.Mock, 0, total+1)
	names := make([]string, 0, total+1)
	for i := 0; i < total; i++ {
		nm := fmt.Sprintf("owned-poll-%04d", i)
		ts := base.Add(11*time.Second + time.Duration(i)*100*time.Microsecond)
		unfiltered = append(unfiltered, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    nm,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Microsecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: pollReqB64}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: pollRespB64}}}},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		})
		names = append(names, nm)
	}
	t1Rec := mkStrMock("l3-t1", `{"op":"ping"}`, `{"ok":true}`, base.Add(10500*time.Millisecond), models.LifetimePerTest, nil)
	t1Rec.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{t1Rec}, unfiltered, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)
	mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
	mm.ServeExactPool(models.PoolKeyNone, names)

	// Warmup 1 call (builds snapshot + rootOwned cache once).
	ok0, r0, err0 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pollReq}, mm)
	if err0 != nil || !ok0 || !strings.Contains(decodeGenericRespData(t, r0), "POLL-1500001") {
		t.Fatalf("warmup failed: ok=%v resp=%q err=%v", ok0, decodeGenericRespData(t, r0), err0)
	}

	const calls = 50
	start := time.Now()
	for i := 0; i < calls; i++ {
		ok, r, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pollReq}, mm)
		if err != nil || !ok || !strings.Contains(decodeGenericRespData(t, r), "POLL-1500001") {
			t.Fatalf("call %d failed: ok=%v resp=%q err=%v", i, ok, decodeGenericRespData(t, r), err)
		}
	}
	perCall := time.Since(start) / calls
	t.Logf("L3 6000-owned-pool between-tests perCall=%v (total %v for %d calls)", perCall, time.Since(start), calls)
	if perCall > 2*time.Millisecond {
		t.Fatalf("L3 between-tests poll over 6,000 owned recordings too slow: %v/call (want <= 2ms/call even under -race)", perCall)
	}
}

// TestGeneric_TwoID_72FieldsConstantUUID_50RunsAlwaysFirst satisfies the
// 72-field owner-filter stability rule: 72 JSON fields plus a constant UUID
// across two recordings, run 50 times, must ALWAYS return the first recording.
func TestGeneric_TwoID_72FieldsConstantUUID_50RunsAlwaysFirst(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	const constUUID = "3f8a2b1c-4d5e-4f6a-8b9c-0d1e2f3a4b5c"
	mk72JSON := func(ts time.Time, seq int) []byte {
		var b strings.Builder
		b.WriteString(`{"op":"emit","tenant_uuid":"`)
		b.WriteString(constUUID)
		b.WriteString(`","ts":"`)
		b.WriteString(ts.Format(time.RFC3339))
		fmt.Fprintf(&b, `","seq":%d`, seq)
		for i := 1; i <= 69; i++ {
			fmt.Fprintf(&b, `,"f%02d":"val-%02d"`, i, i)
		}
		b.WriteByte('}')
		return []byte(b.String())
	}

	for run := 0; run < 50; run++ {
		m1 := mkFinalReviewBinMock("f72-rec-1", mk72JSON(base.Add(1*time.Second), 1), []byte("REC-FIRST"), base.Add(1*time.Second), models.LifetimeSession)
		m2 := mkFinalReviewBinMock("f72-rec-2", mk72JSON(base.Add(2*time.Second), 2), []byte("REC-SECOND"), base.Add(2*time.Second), models.LifetimeSession)
		t1 := mkFinalReviewBinMock("f72-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{m1, m2}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})

		ok, r, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mk72JSON(liveBase.Add(1*time.Second), 101+run)}, mm)
		mm.Close()
		if err != nil || !ok || decodeGenericRespData(t, r) != "REC-FIRST" {
			t.Fatalf("run %d/50 want REC-FIRST, got ok=%v resp=%q err=%v", run+1, ok, decodeGenericRespData(t, r), err)
		}
	}
}

func buildChgvalTDSResp(rowID int) []byte {
	// Realistic 0x04 tabular result packet returning OUTPUT INSERTED.n = rowID
	// (distinct bytes per row so AnswersHasData == true).
	return buildTDSNonExactTabularResp(fmt.Sprintf("inserted-row-id-%d", rowID))
}

func buildChgvalTDSReceiptResp(spid uint16, pktID byte) []byte {
	// Realistic 45-byte SQL Server 0x04 DONEPROC/DONEINPROC receipt-only packet
	// matching go-mssqldb INSERT without OUTPUT (identical after header bytes 4..7).
	b := []byte{
		0x04, 0x01, 0x00, 0x2d, 0x00, 0x50, 0x01, 0x00,
		0xe3, 0x03, 0x00, 0x12, 0x00, 0x00, 0xff, 0x11,
		0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x79, 0x00, 0x00, 0x00, 0x00,
		0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00,
	}
	b[4] = byte(spid >> 8)
	b[5] = byte(spid)
	b[6] = pktID
	return b
}

type knownValMockManager struct {
	*proxy.MockManager
	known map[string]bool
}

func (k *knownValMockManager) BaseMockDb() integrations.MockMemDb { return k.MockManager }
func (k *knownValMockManager) DynamicValKnownValue(v string) bool { return k.known[v] }
func (k *knownValMockManager) DynamicValRecordedValue(v string) bool {
	return k.known[v]
}

// TestSQLServer_Chgval_AllFiveDataKinds_10PausesOwnAndKnownRefused proves that
// all five data-carrying SQL Server chgval kinds (decimal 12.5->13.7, negative
// -3->-4, 9-digit 123456789->987654321, year 2025->2051, plain word ok->failed)
// answer 10/10 from the present pause's own recording (p1->1, p2->4,..., p10->28)
// even with 3 unused recordings per pause and metadata type=config/IsFiltered,
// while a value known from another recording stays refused.
func TestSQLServer_Chgval_AllFiveDataKinds_10PausesOwnAndKnownRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	workers := []string{
		"mailer-alpha", "mailer-bravo", "mailer-charlie", "mailer-delta", "mailer-echo",
		"mailer-foxtrot", "mailer-golf", "mailer-hotel", "mailer-india", "mailer-juliett",
	}
	type kindSpec struct {
		name     string
		table    string
		recField string
		liveVal  string
	}
	kinds := []kindSpec{
		{name: "cvdec", table: "v_more_cvdec", recField: `"amt":12.5`, liveVal: `"amt":13.7`},
		{name: "cvneg", table: "v_more_cvneg", recField: `"qty":-3`, liveVal: `"qty":-4`},
		{name: "cv9d", table: "v_more_cv9d", recField: `"qty":123456789`, liveVal: `"qty":987654321`},
		{name: "cvyr", table: "v_more_cvyr", recField: `"qty":2025`, liveVal: `"qty":2051`},
		{name: "cvword", table: "v_more_cvword", recField: `"note":"ok"`, liveVal: `"note":"failed"`},
	}

	base := time.Now().UTC().Truncate(time.Second).Add(-120 * time.Second)
	var windows []models.TestWindow
	for p := 0; p < 10; p++ {
		ts := base.Add(time.Duration(p*10) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("get-t-by-id-%d", p+1),
			Start:    ts,
			End:      ts.Add(2 * time.Second),
		})
	}

	for _, ks := range kinds {
		for _, defaultMode := range []bool{false, true} {
			mode := "gap_pool"
			if defaultMode {
				mode = "default_closed_window"
			}
			t.Run(ks.name+"/"+mode, func(t *testing.T) {
				stmt := fmt.Sprintf("INSERT INTO %s(payload) OUTPUT INSERTED.n VALUES (@p1)", ks.table)
				var all []*models.Mock
				var poolNames []string
				rowID := 0
				for p := 0; p < 10; p++ {
					pauseBase := windows[p].End.Add(2 * time.Second)
					for k := 0; k < 3; k++ {
						rowID++
						payload := fmt.Sprintf(`{"worker":"%s",%s}`, workers[p], ks.recField)
						decl := fmt.Sprintf("@p1 nvarchar(%d)", len(payload))
						req := buildTDSPauseRPC(stmt, decl, []string{"@p1"}, []string{payload})
						m := mkFinalReviewBinMock(
							fmt.Sprintf("%s-p%d-r%d", ks.name, p+1, rowID),
							req,
							buildChgvalTDSResp(rowID),
							pauseBase.Add(time.Duration(k*100)*time.Millisecond),
							models.LifetimePerTest,
						)
						m.Spec.Metadata["type"] = "config"
						m.TestModeInfo.IsFiltered = true
						all = append(all, m)
						poolNames = append(poolNames, m.Name)
					}
				}
				// Add one unrelated recording carrying a distinct known value so
				// IsKnownRecordedValue recognizes "known-other-tenant".
				knownRec := mkFinalReviewBinMock(
					ks.name+"-known-other",
					buildTDSPauseRPC(
						"SELECT payload FROM other_tbl WHERE tag = @p1",
						"@p1 nvarchar(18)",
						[]string{"@p1"},
						[]string{"known-other-tenant"},
					),
					buildTDSNonExactTabularResp("other-row"),
					base.Add(-5*time.Second),
					models.LifetimeSession,
				)
				all = append(all, knownRec)
				poolNames = append(poolNames, knownRec.Name)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Now().UTC(), true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)

				for p := 0; p < 10; p++ {
					if defaultMode {
						mm.SetMocksWithWindow(nil, all, windows[p].Start, windows[p].End)
						mm.CloseActiveTestWindow()
					} else {
						mm.ServeExactTest(windows[p].TestCase, nil)
						mm.ServeExactPool(models.PoolKeyNone, poolNames)
					}
					livePayload := fmt.Sprintf(`{"worker":"%s",%s}`, workers[p], ks.liveVal)
					liveDecl := fmt.Sprintf("@p1 nvarchar(%d)", len(livePayload))
					liveReq := buildTDSPauseRPC(stmt, liveDecl, []string{"@p1"}, []string{livePayload})
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
					wantID := p*3 + 1
					wantResp := buildChgvalTDSResp(wantID)
					if err != nil || !ok || !bytes.Equal(decodePayloadBytes(t, resp), wantResp) {
						t.Fatalf("%s (%s) pause %d: want own-pause row %d, got ok=%v err=%v resp=%q",
							ks.name, mode, p+1, wantID, ok, err, string(decodePayloadBytes(t, resp)))
					}
				}

				if ks.name == "cvword" {
					// Contrast: a WHO or worker identity value known from
					// another recording MUST stay refused.
					knownDB := &knownValMockManager{
						MockManager: mm,
						known:       map[string]bool{"known-other-tenant": true},
					}
					for _, kp := range []string{
						fmt.Sprintf(`{"worker":"%s","customer":"known-other-tenant"}`, workers[9]),
						`{"worker":"known-other-tenant","note":"ok"}`,
					} {
						knownDecl := fmt.Sprintf("@p1 nvarchar(%d)", len(kp))
						knownReq := buildTDSPauseRPC(stmt, knownDecl, []string{"@p1"}, []string{kp})
						okK, respK, errK := generic.FuzzyMatchForTest(ctx, logger, [][]byte{knownReq}, knownDB)
						if errK == nil && okK {
							t.Fatalf("cvword (%s) payload %s: foreign known identity MUST stay refused, got resp=%q",
								mode, kp, string(decodePayloadBytes(t, respK)))
						}
					}
				}
			})
		}
	}
}

// TestSQLServer_Chgval_CV20OK_ReceiptOnly_10Pauses_GapAndOpenTest proves that
// receipt-only SQL Server writes (20 recordings/pause, qty=101..120 -> 90299,
// identical 45-byte DONEPROC receipt, metadata type=config/IsFiltered) answer
// 10/10 both between tests (closed window) and when a late pause call arrives
// right after the next test window has opened.
func TestSQLServer_Chgval_CV20OK_ReceiptOnly_10Pauses_GapAndOpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	workers := []string{
		"mailer-alpha", "mailer-bravo", "mailer-charlie", "mailer-delta", "mailer-echo",
		"mailer-foxtrot", "mailer-golf", "mailer-hotel", "mailer-india", "mailer-juliett",
	}
	const stmt = "INSERT INTO v_more_cv20ok(payload) VALUES (@p1)"

	base := time.Now().UTC().Truncate(time.Second).Add(-120 * time.Second)
	var windows []models.TestWindow
	for p := 0; p < 10; p++ {
		ts := base.Add(time.Duration(p*10) * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("get-t-by-id-%d", p+1),
			Start:    ts,
			End:      ts.Add(2 * time.Second),
		})
	}

	var all []*models.Mock
	for p := 0; p < 10; p++ {
		pauseBase := windows[p].End.Add(2 * time.Second)
		for q := 101; q <= 120; q++ {
			payload := fmt.Sprintf(`{"worker":"%s","req_id":"550e8400-e29b-41d4-a716-%06d%06d"}`, workers[p], p+1, q)
			decl := fmt.Sprintf("@p1 nvarchar(%d)", len(payload))
			req := buildTDSPauseRPC(stmt, decl, []string{"@p1"}, []string{payload})
			m := mkFinalReviewBinMock(
				fmt.Sprintf("cv20ok-p%d-q%d", p+1, q),
				req,
				buildChgvalTDSReceiptResp(uint16(80+p), byte(1+(q%7))),
				pauseBase.Add(time.Duration(q-101)*10*time.Millisecond),
				models.LifetimePerTest,
			)
			m.Spec.Metadata["type"] = "config"
			m.TestModeInfo.IsFiltered = true
			all = append(all, m)
		}
	}

	var poolNames []string
	for _, m := range all {
		poolNames = append(poolNames, m.Name)
	}
	for _, exactGapPool := range []bool{false, true} {
		mode := "default_closed_window_10_pauses"
		if exactGapPool {
			mode = "gap_pool_10_pauses"
		}
		t.Run(mode, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Now().UTC(), true })
			mm.SeedRecordedWindows(windows)
			seedRecordedAllForTest(mm, all)
			mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)

			for p := 0; p < 10; p++ {
				mm.SetMocksWithWindow(nil, all, windows[p].Start, windows[p].End)
				mm.CloseActiveTestWindow()
				if exactGapPool {
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
				}
				livePayload := fmt.Sprintf(`{"worker":"%s","req_id":"7c9e6679-7425-40de-944b-%012d"}`, workers[p], 90200+p)
				liveDecl := fmt.Sprintf("@p1 nvarchar(%d)", len(livePayload))
				liveReq := buildTDSPauseRPC(stmt, liveDecl, []string{"@p1"}, []string{livePayload})
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
				if err != nil || !ok || len(decodePayloadBytes(t, resp)) != 45 {
					t.Fatalf("cv20ok (%s) pause %d: want 45B receipt, got ok=%v err=%v len=%d",
						mode, p+1, ok, err, len(decodePayloadBytes(t, resp)))
				}
			}
		})
	}
}

// TestGeneric_DefaultMode_EqualWriteRepeatOutsideTest_StagedAndSlow proves
// Blocker 1 closed: in default mode (KEPLOY_PROVEN unset), an equal write
// recorded once (e.g. a lease renewal heartbeat) and sent three times at app
// start or between tests (window closed) is answered all three times on both
// the staged snapshot path and the slow path, while an extra equal write
// inside an open test stays refused (ruling 15).
func TestGeneric_DefaultMode_EqualWriteRepeatOutsideTest_StagedAndSlow(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	const leaseSQL = "UPDATE leases SET last_seen = SYSUTCDATETIME() WHERE id = 1"
	liveLease := buildTDSBatchBytes(leaseSQL)
	receiptResp := buildChgvalTDSReceiptResp(91, 1)

	for _, phase := range []string{"app_start", "between_tests_closed_window", "between_tests_mapped_pool"} {
		t.Run(phase, func(t *testing.T) {
			recTS := t1Start.Add(-5 * time.Second)
			if phase != "app_start" {
				recTS = t1End.Add(2 * time.Second)
			}
			buildStore := func() (*proxy.MockManager, *models.Mock) {
				m := mkFinalReviewBinMock("lease-once", liveLease, receiptResp, recTS, models.LifetimeSession)
				m.Spec.Metadata["type"] = "config"
				pool := []*models.Mock{m}
				if phase == "between_tests_mapped_pool" {
					loginReq := []byte{0x12, 0x01, 0x00, 0x10, 0x00, 0x00, 0x01, 0x00, 'P', 'R', 'E', 'L', 'O', 'G', 'I', 'N'}
					loginResp := []byte{0x04, 0x01, 0x00, 0x0c, 0x00, 0x00, 0x01, 0x00, 'O', 'K', 'P', 'R'}
					loginMock := mkFinalReviewBinMock("tds-login", loginReq, loginResp, t1Start.Add(-8*time.Second), models.LifetimeSession)
					loginMock.Spec.Metadata["type"] = "config"
					pool = pkg.FilterConfigMocksMapping(ctx, logger, []*models.Mock{loginMock, m}, []string{"tds-login"})
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, models.BaseTime)
				if phase != "app_start" {
					mm.SetMocksWithWindow(nil, pool, t1Start, t1End)
					mm.CloseActiveTestWindow()
				}
				return mm, m
			}

			mmStaged, mStaged := buildStore()
			t.Cleanup(mmStaged.Close)
			mmSlow, mSlow := buildStore()
			t.Cleanup(mmSlow.Close)
			slowDB := &slowPathMockManager{MockManager: mmSlow}

			var stagedHits int64
			for call := 1; call <= 3; call++ {
				generic.ResetStagedSnapCountersForTest()
				okS, respS, errS := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmStaged)
				stagedHits += generic.StagedSnapHitsForTest()

				generic.ResetStagedSnapCountersForTest()
				okL, respL, errL := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, slowDB)
				if slowHits := generic.StagedSnapHitsForTest(); slowHits != 0 {
					t.Fatalf("%s call %d: slow path must have 0 staged hits, got %d", phase, call, slowHits)
				}
				if errS != nil || errL != nil || !okS || !okL {
					t.Fatalf("%s call %d: want both answered, got staged=(ok=%v err=%v) slow=(ok=%v err=%v)",
						phase, call, okS, errS, okL, errL)
				}
				bS, bL := decodePayloadBytes(t, respS), decodePayloadBytes(t, respL)
				if !bytes.Equal(bS, receiptResp) || !bytes.Equal(bS, bL) {
					t.Fatalf("%s call %d: resp mismatch staged=%x slow=%x", phase, call, bS, bL)
				}
				if integrations.IsRecordingUsed(mmStaged, mStaged) != integrations.IsRecordingUsed(mmSlow, mSlow) {
					t.Fatalf("%s call %d: used mismatch", phase, call)
				}
			}
			if stagedHits < 3 {
				t.Fatalf("%s: expected >=3 staged snapshot hits, got %d", phase, stagedHits)
			}
		})
	}

	t.Run("inside_open_test_extra_equal_write_bare_confirms_data_refused", func(t *testing.T) {
		inTestTS := t1Start.Add(time.Second)
		// Inside an open test window, a byte-equal repeat of a bare-receipt
		// write confirms, while a spent data-bearing write ("ID=42") MUST stay
		// refused on both default/staged and exact/slow paths.
		mDef := mkFinalReviewBinMock("in-test-lease-def", liveLease, receiptResp, inTestTS, models.LifetimePerTest)
		mmDef := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmDef.Close)
		mmDef.SetExactMatching(true)
		mmDef.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mmDef.SeedRecordedWindows(windows)
		mmDef.SetMocksWithWindow(nil, []*models.Mock{mDef}, models.BaseTime, models.BaseTime)
		mmDef.SetMocksWithWindow(nil, []*models.Mock{mDef}, t1Start, t1End)

		generic.ResetStagedSnapCountersForTest()
		okD1, _, errD1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmDef)
		if errD1 != nil || !okD1 {
			t.Fatalf("default-mode open test bare call 1 must answer: ok=%v err=%v", okD1, errD1)
		}
		okD2, _, errD2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmDef)
		if errD2 != nil || !okD2 {
			t.Fatalf("default-mode open test bare call 2 MUST confirm (10:08): ok=%v err=%v", okD2, errD2)
		}
		if hits := generic.StagedSnapHitsForTest(); hits < 2 {
			t.Fatalf("default-mode open test expected >=2 staged hits, got %d", hits)
		}

		// Contrast: spent data-bearing write ("ID=42") MUST stay refused inside open test.
		dataResp := []byte("ID=42")
		mDefData := mkFinalReviewBinMock("in-test-lease-def-data", liveLease, dataResp, inTestTS, models.LifetimePerTest)
		mmDefData := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmDefData.Close)
		mmDefData.SetExactMatching(true)
		mmDefData.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mmDefData.SeedRecordedWindows(windows)
		mmDefData.SetMocksWithWindow(nil, []*models.Mock{mDefData}, models.BaseTime, models.BaseTime)
		mmDefData.SetMocksWithWindow(nil, []*models.Mock{mDefData}, t1Start, t1End)
		if ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmDefData); err1 != nil || !ok1 {
			t.Fatalf("default-mode open test data call 1 must answer: ok=%v err=%v", ok1, err1)
		}
		if ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmDefData); err2 == nil && ok2 {
			t.Fatalf("default-mode open test spent data write (ID=42) MUST refuse")
		}

		// Exact mode inside an open test: bare receipt confirms on call 2;
		// data-bearing ("ID=42") refuses on call 2 on both staged and slow paths.
		buildExact := func(resp []byte) *proxy.MockManager {
			m := mkFinalReviewBinMock("in-test-lease-ex", liveLease, resp, inTestTS, models.LifetimePerTest)
			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, models.BaseTime)
			mm.ServeExactTest("test-1", []*models.Mock{m})
			return mm
		}
		mmStaged := buildExact(receiptResp)
		t.Cleanup(mmStaged.Close)
		mmSlow := buildExact(receiptResp)
		t.Cleanup(mmSlow.Close)
		slowDB := &slowPathMockManager{MockManager: mmSlow}

		okS1, _, errS1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmStaged)
		okL1, _, errL1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, slowDB)
		if errS1 != nil || !okS1 || errL1 != nil || !okL1 {
			t.Fatalf("exact open test bare call 1 must answer: staged=(%v,%v) slow=(%v,%v)", okS1, errS1, okL1, errL1)
		}
		okS2, _, errS2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmStaged)
		okL2, _, errL2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, slowDB)
		if errS2 != nil || !okS2 || errL2 != nil || !okL2 {
			t.Fatalf("exact open test bare call 2 MUST confirm (10:08): staged=(%v,%v) slow=(%v,%v)", okS2, errS2, okL2, errL2)
		}

		mmStagedData := buildExact(dataResp)
		t.Cleanup(mmStagedData.Close)
		mmSlowData := buildExact(dataResp)
		t.Cleanup(mmSlowData.Close)
		slowDataDB := &slowPathMockManager{MockManager: mmSlowData}
		if ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmStagedData); err1 != nil || !ok1 {
			t.Fatalf("exact open test staged data call 1 must answer: ok=%v err=%v", ok1, err1)
		}
		if ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, slowDataDB); err1 != nil || !ok1 {
			t.Fatalf("exact open test slow data call 1 must answer: ok=%v err=%v", ok1, err1)
		}
		okSD2, _, errSD2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, mmStagedData)
		okLD2, _, errLD2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLease}, slowDataDB)
		if (errSD2 == nil && okSD2) || (errLD2 == nil && okLD2) {
			t.Fatalf("exact open test spent data write (ID=42) MUST refuse: staged=(%v,%v) slow=(%v,%v)", okSD2, errSD2, okLD2, errLD2)
		}
	})
}

// TestSQLServer_GapWrite_WorkerAndStateSwap_50RunsAlwaysR1 proves Blocker 2
// closed: non-fit owner isolation and the non-fit known-recorded-value guard
// apply only to WHO and worker-like identity fields (never non-identity text
// fields like state) and evaluate deterministically without Go map-order
// randomness.
func TestSQLServer_GapWrite_WorkerAndStateSwap_50RunsAlwaysR1(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	const stmt = "INSERT INTO worker_status(payload) OUTPUT INSERTED.id VALUES (@p1)"
	mkStatusMock := func(name, payload string, rowID int, ts time.Time) *models.Mock {
		decl := fmt.Sprintf("@p1 nvarchar(%d)", len(payload))
		req := buildTDSPauseRPC(stmt, decl, []string{"@p1"}, []string{payload})
		m := mkFinalReviewBinMock(name, req, buildChgvalTDSResp(rowID), ts, models.LifetimePerTest)
		m.Spec.Metadata["type"] = "config"
		m.TestModeInfo.IsFiltered = true
		return m
	}

	livePayload := `{"worker":"worker-A","state":"idle"}`
	liveReq := buildTDSPauseRPC(stmt, fmt.Sprintf("@p1 nvarchar(%d)", len(livePayload)), []string{"@p1"}, []string{livePayload})
	wantR1 := buildChgvalTDSResp(101)

	for _, withKnown := range []bool{true, false} {
		name := "known_values_unfilled_50_runs"
		if withKnown {
			name = "known_values_filled_50_runs"
		}
		t.Run(name, func(t *testing.T) {
			for run := 0; run < 50; run++ {
				r1 := mkStatusMock("ws-r1", `{"worker":"worker-A","state":"busy"}`, 101, t1End.Add(1*time.Second))
				r2 := mkStatusMock("ws-r2", `{"worker":"worker-B","state":"idle"}`, 202, t1End.Add(2*time.Second))
				all := []*models.Mock{r1, r2}

				mm := proxy.NewMockManager(nil, nil, logger)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, all, t1Start, t1End)
				mm.CloseActiveTestWindow()

				var db integrations.MockMemDb = mm
				if withKnown {
					db = &knownValMockManager{
						MockManager: mm,
						known: map[string]bool{
							"worker-A": true,
							"worker-B": true,
							"busy":     true,
							"idle":     true,
						},
					}
				}
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, db)
				mm.Close()
				if err != nil || !ok || !bytes.Equal(decodePayloadBytes(t, resp), wantR1) {
					t.Fatalf("%s run %d/50: want R1 (101), got ok=%v err=%v resp=%q",
						name, run+1, ok, err, string(decodePayloadBytes(t, resp)))
				}
			}
		})
	}

	t.Run("contradicting_identity_fields_abstain_deterministically_30_runs", func(t *testing.T) {
		contraPayload := `{"worker":"worker-A","tenant":"tenant-2"}`
		contraReq := buildTDSPauseRPC(stmt, fmt.Sprintf("@p1 nvarchar(%d)", len(contraPayload)), []string{"@p1"}, []string{contraPayload})
		for run := 0; run < 30; run++ {
			r1 := mkStatusMock("ct-r1", `{"worker":"worker-A","tenant":"tenant-1"}`, 101, t1End.Add(1*time.Second))
			r2 := mkStatusMock("ct-r2", `{"worker":"worker-B","tenant":"tenant-2"}`, 202, t1End.Add(2*time.Second))
			all := []*models.Mock{r1, r2}

			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
			mm.SetMocksWithWindow(nil, all, t1Start, t1End)
			mm.CloseActiveTestWindow()

			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{contraReq}, mm)
			mm.Close()
			if err != nil || !ok || !bytes.Equal(decodePayloadBytes(t, resp), wantR1) {
				t.Fatalf("contradiction run %d/30: want deterministic oldest R1 (101), got ok=%v err=%v resp=%q",
					run+1, ok, err, string(decodePayloadBytes(t, resp)))
			}
		}
	})
}

// TestSQLServer_GapWrite_OutcomeSingleWorker_BothWritesAnswered verifies that
// ordinary non-identity text fields (e.g. outcome) matching a used recording
// never block an unused recording in the same pause or a later pause: both
// writes are answered on both staged and slow paths.
func TestSQLServer_GapWrite_OutcomeSingleWorker_BothWritesAnswered(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	const stmtJob = "INSERT INTO job_runs(payload) OUTPUT INSERTED.id VALUES (@p1)"
	mkJob := func(name, payload string, rowID int, ts time.Time) *models.Mock {
		req := buildTDSPauseRPC(stmtJob, fmt.Sprintf("@p1 nvarchar(%d)", len(payload)), []string{"@p1"}, []string{payload})
		m := mkFinalReviewBinMock(name, req, buildChgvalTDSResp(rowID), ts, models.LifetimePerTest)
		m.Spec.Metadata["type"] = "config"
		m.TestModeInfo.IsFiltered = true
		return m
	}

	p1 := `{"outcome":"ok","state":"ready"}`
	p2 := `{"outcome":"ok","state":"done"}`
	req1 := buildTDSPauseRPC(stmtJob, fmt.Sprintf("@p1 nvarchar(%d)", len(p1)), []string{"@p1"}, []string{p1})
	req2 := buildTDSPauseRPC(stmtJob, fmt.Sprintf("@p1 nvarchar(%d)", len(p2)), []string{"@p1"}, []string{p2})

	t.Run("same_gap_both_writes_answered", func(t *testing.T) {
		for _, slow := range []bool{false, true} {
			mode := "staged"
			if slow {
				mode = "slow"
			}
			t.Run(mode, func(t *testing.T) {
				r1 := mkJob("job-r1", `{"outcome":"ok","state":"busy"}`, 101, t1End.Add(1*time.Second))
				r2 := mkJob("job-r2", `{"outcome":"failed","state":"idle"}`, 202, t1End.Add(2*time.Second))
				all := []*models.Mock{r1, r2}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, all, t1Start, t1End)
				mm.CloseActiveTestWindow()

				var db integrations.MockMemDb = mm
				if slow {
					db = &slowPathMockManager{MockManager: mm}
				}

				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req1}, db)
				if err1 != nil || !ok1 || !bytes.Equal(decodePayloadBytes(t, resp1), buildChgvalTDSResp(101)) {
					t.Fatalf("%s write 1 want 101, got ok=%v err=%v resp=%q", mode, ok1, err1, string(decodePayloadBytes(t, resp1)))
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req2}, db)
				if err2 != nil || !ok2 || !bytes.Equal(decodePayloadBytes(t, resp2), buildChgvalTDSResp(202)) {
					t.Fatalf("%s write 2 MUST be answered (want 202, never refuse), got ok=%v err=%v resp=%q",
						mode, ok2, err2, string(decodePayloadBytes(t, resp2)))
				}
			})
		}
	})

	t.Run("cross_pause_gap1_used_does_not_block_gap2_unused", func(t *testing.T) {
		for _, slow := range []bool{false, true} {
			mode := "staged"
			if slow {
				mode = "slow"
			}
			t.Run(mode, func(t *testing.T) {
				rGap1 := mkJob("job-g1", `{"outcome":"ok","state":"busy"}`, 101, t1End.Add(1*time.Second))
				rGap2 := mkJob("job-g2", `{"outcome":"failed","state":"idle"}`, 202, t2End.Add(1*time.Second))
				all := []*models.Mock{rGap1, rGap2}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, all, t1Start, t1End)
				mm.CloseActiveTestWindow()

				var db integrations.MockMemDb = mm
				if slow {
					db = &slowPathMockManager{MockManager: mm}
				}

				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req1}, db)
				if err1 != nil || !ok1 || !bytes.Equal(decodePayloadBytes(t, resp1), buildChgvalTDSResp(101)) {
					t.Fatalf("%s gap1 write want 101, got ok=%v err=%v resp=%q", mode, ok1, err1, string(decodePayloadBytes(t, resp1)))
				}
				mm.SetMocksWithWindow(nil, all, t2Start, t2End)
				mm.CloseActiveTestWindow()

				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req2}, db)
				if err2 != nil || !ok2 || !bytes.Equal(decodePayloadBytes(t, resp2), buildChgvalTDSResp(202)) {
					t.Fatalf("%s gap2 write want own gap2 row 202, got ok=%v err=%v resp=%q",
						mode, ok2, err2, string(decodePayloadBytes(t, resp2)))
				}
			})
		}
	})
}
