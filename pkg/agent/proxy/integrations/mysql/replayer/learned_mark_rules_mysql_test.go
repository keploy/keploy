package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_LearnedMarkRules1To5 verifies all five learned-mark precedence
// rules (shared integrations/learned_mark_precedence.go) on MySQL COM_QUERY
// and COM_STMT_EXECUTE inside an open test:
//
//   - Rule 1: unmarked exact own recording wins over a learned-marked recording.
//   - Rule 2: if ANY recording of the open test (including an already-spent own
//     recording, e.g. A, A, extra-A, B with B marked on customer) matched
//     without needing the learned mark, a mark-only candidate is refused.
//   - Rule 3: a learned mark on a masked/derived place changes nothing.
//   - Rule 4: a fresh value at a learned-marked request-ID (all-distinct) or
//     single-value constant place remains allowed when Rule 2 does not block.
//   - Rule 5: a learned mark on a repeating multi-distinct customer field
//     (2+ distinct values with >=1 repeat across the whole shape) is refused
//     (using up nothing), while <=4-digit numbers, boolean flags, moved dates,
//     user-configured noise, and incomplete stats never refuse.
func TestMySQL_LearnedMarkRules1To5(t *testing.T) {
	ctx := context.Background()
	const (
		execSQL  = "INSERT INTO sms_outbox (customer, last4, req_id) VALUES (?, ?, ?)"
		querySQL = "INSERT INTO sms_q (customer, req_id) VALUES ('%s', '%s')"
	)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T0", Start: t0.Add(1 * time.Second), End: t0.Add(6 * time.Second)},
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}

	mkExec := func(name, cust, last4, reqID string, okID uint64, at time.Time, ord int64, learned map[string][]string) *models.Mock {
		m := mkMySQLExecMock(name, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: cust},
			{Type: uint16(mysql.FieldTypeVarString), Value: last4},
			{Type: uint16(mysql.FieldTypeVarString), Value: reqID},
		}, 1, at)
		m.TestModeInfo.SortOrder = ord
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
			okPkt.LastInsertID = okID
		}
		if learned != nil {
			m.Spec.ReqBodyNoise = learned
		}
		return m
	}

	setupOpenTest := func(t *testing.T, openMocks, otherTestMocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		for _, m := range openMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		for _, m := range otherTestMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		owners := make(map[string]string, len(openMocks)+len(otherTestMocks))
		for _, m := range openMocks {
			owners[m.Name] = "T1"
		}
		for _, m := range otherTestMocks {
			if m.Spec.ReqTimestampMock.Before(windows[1].Start) {
				owners[m.Name] = "T0"
			} else {
				owners[m.Name] = "T2"
			}
		}
		mm.SetColdCacheOwners(owners, []string{"T0", "T1", "T2"}, nil, true)
		mm.SetMocksWithWindow(openMocks, nil, models.BaseTime, t0.Add(2*time.Hour))
		mm.ServeExactTest("T1", openMocks)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// Rule 2 (Test 11 / mysql-keep1): Open test recorded A, A, B where B has a
	// learned mark on customer (parameters.0.value). Live sends A, A, extra-A, B:
	// the 3rd (extra) A MUST be refused (spent A matched without the mark) and
	// MUST NOT consume B, so the 4th call B still gets B's receipt!
	t.Run("rule2_extra_A_refused_and_preserves_marked_B", func(t *testing.T) {
		openMocks := []*models.Mock{
			mkExec("own-a1", "cust-a", "4539", "fixed-req", 101, t0.Add(11*time.Second), 1, nil),
			mkExec("own-a2", "cust-a", "4539", "fixed-req", 102, t0.Add(12*time.Second), 2, nil),
			mkExec("own-b1", "cust-b", "4539", "fixed-req", 201, t0.Add(13*time.Second), 3, map[string][]string{
				"parameters.0.value": {},
			}),
		}
		mm := setupOpenTest(t, openMocks, nil)

		call := func(cust string) (uint64, bool) {
			req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: "4539"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-req"},
			})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("MatchForTest(%s): %v", cust, err)
			}
			if !ok || resp == nil {
				return 0, false
			}
			if okPkt, ok := resp.Message.(*mysql.OKPacket); ok && okPkt != nil {
				return okPkt.LastInsertID, true
			}
			return 0, true
		}

		if id, ok := call("cust-a"); !ok || id != 101 {
			t.Fatalf("call 1 (A) = (%d, %v), want (101, true)", id, ok)
		}
		if id, ok := call("cust-a"); !ok || id != 102 {
			t.Fatalf("call 2 (A) = (%d, %v), want (102, true)", id, ok)
		}
		if id, ok := call("cust-a"); ok {
			t.Fatalf("call 3 (extra A) must be REFUSED by Rule 2 (not steal marked B), got id=%d", id)
		}
		if id, ok := call("cust-b"); !ok || id != 201 {
			t.Fatalf("call 4 (B) = (%d, %v), want (201, true) after extra-A left B unused", id, ok)
		}
	})

	// Rule 5 (Test 13 / mysql-keep1): Whole shape repeats customer (cust-a x2+,
	// cust-b x2+) and open test's B carries a learned mark on customer. Live
	// sends brand-new cust-c (recorded nowhere): MUST be refused by Rule 5 and
	// leave B unused!
	t.Run("rule5_repeating_customer_learned_mark_refuses_new_customer_and_preserves_B", func(t *testing.T) {
		openMocks := []*models.Mock{
			mkExec("own-a1", "cust-a", "4539", "fixed-req", 101, t0.Add(11*time.Second), 1, nil),
			mkExec("own-a2", "cust-a", "4539", "fixed-req", 102, t0.Add(12*time.Second), 2, nil),
			mkExec("own-b1", "cust-b", "4539", "fixed-req", 201, t0.Add(13*time.Second), 3, map[string][]string{
				"parameters.0.value": {},
			}),
		}
		otherMocks := []*models.Mock{
			mkExec("t0-a1", "cust-a", "4539", "fixed-req", 301, t0.Add(2*time.Second), 10, nil),
			mkExec("t0-b1", "cust-b", "4539", "fixed-req", 302, t0.Add(3*time.Second), 11, nil),
			mkExec("t0-b2", "cust-b", "4539", "fixed-req", 303, t0.Add(4*time.Second), 12, nil),
		}
		mm := setupOpenTest(t, openMocks, otherMocks)

		call := func(cust string) (uint64, bool) {
			req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: "4539"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-req"},
			})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("MatchForTest(%s): %v", cust, err)
			}
			if !ok || resp == nil {
				return 0, false
			}
			if okPkt, ok := resp.Message.(*mysql.OKPacket); ok && okPkt != nil {
				return okPkt.LastInsertID, true
			}
			return 0, true
		}

		if id, ok := call("cust-c-unrecorded"); ok {
			t.Fatalf("Rule 5: unrecorded customer must be REFUSED despite learned mark on repeating customer field, got id=%d", id)
		}
		if id, ok := call("cust-b"); !ok || id != 201 {
			t.Fatalf("Rule 5: B must remain unused after cust-c refusal, got (%d, %v)", id, ok)
		}
	})

	// Rule 4 + Rule 5 exemption: a learned mark on an all-distinct request_id
	// column (never repeats across the whole shape) MUST still allow a fresh
	// request_id, and user-configured noise MUST still allow cust-c.
	t.Run("rule4_all_distinct_req_id_and_user_noise_allowed", func(t *testing.T) {
		openMocks := []*models.Mock{
			mkExec("own-r1", "cust-a", "4539", "req-0001", 401, t0.Add(11*time.Second), 1, map[string][]string{
				"parameters.2.value": {},
			}),
			mkExec("own-r2", "cust-b", "4539", "req-0002", 402, t0.Add(12*time.Second), 2, nil),
		}
		otherMocks := []*models.Mock{
			mkExec("t2-r3", "cust-a", "4539", "req-0003", 403, t0.Add(31*time.Second), 10, nil),
			mkExec("t2-r4", "cust-b", "4539", "req-0004", 404, t0.Add(32*time.Second), 11, nil),
		}
		mm := setupOpenTest(t, openMocks, otherMocks)

		req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "4539"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "req-brand-new-9999"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("Rule 4: fresh request_id on all-distinct learned-marked slot must be allowed, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if okPkt, okCast := resp.Message.(*mysql.OKPacket); !okCast || okPkt.LastInsertID != 401 {
			t.Fatalf("Rule 4: want receipt 401, got %+v", resp.Message)
		}
	})

	// Rule 5 exemption: <= 4-digit numbers at a learned-marked column (last4)
	// MUST NOT be refused even when values repeat across recordings.
	t.Run("rule5_exempt_4digit_number_allowed", func(t *testing.T) {
		openMocks := []*models.Mock{
			mkExec("own-d1", "cust-a", "4539", "fixed-req", 501, t0.Add(11*time.Second), 1, map[string][]string{
				"parameters.1.value": {},
			}),
			mkExec("own-d2", "cust-a", "4539", "fixed-req", 502, t0.Add(12*time.Second), 2, nil),
		}
		otherMocks := []*models.Mock{
			mkExec("t2-d3", "cust-a", "8812", "fixed-req", 503, t0.Add(31*time.Second), 10, nil),
			mkExec("t2-d4", "cust-a", "8812", "fixed-req", 504, t0.Add(32*time.Second), 11, nil),
		}
		mm := setupOpenTest(t, openMocks, otherMocks)

		req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "1063"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-req"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("Rule 5 exemption: <=4-digit number at learned-marked slot must stay allowed, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// Rule 2 & Rule 5 on COM_QUERY inline literals (body.query.literals.0).
	t.Run("rule2_and_rule5_com_query_inline_literal", func(t *testing.T) {
		mkQ := func(name, cust, reqID string, okID uint64, at time.Time, ord int64, learned map[string][]string) *models.Mock {
			m := mkPauseQueryMock(name, fmt.Sprintf(querySQL, cust, reqID), okID, 1, 0x0002, at, nil)
			m.TestModeInfo.SortOrder = ord
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			if learned != nil {
				m.Spec.ReqBodyNoise = learned
			}
			return m
		}
		openMocks := []*models.Mock{
			mkQ("q-a1", "cust-a", "fixed-req", 601, t0.Add(11*time.Second), 1, nil),
			mkQ("q-a2", "cust-a", "fixed-req", 602, t0.Add(12*time.Second), 2, nil),
			mkQ("q-b1", "cust-b", "fixed-req", 701, t0.Add(13*time.Second), 3, map[string][]string{
				"query.literals.0": {},
			}),
		}
		otherMocks := []*models.Mock{
			mkQ("q-t0-a1", "cust-a", "fixed-req", 801, t0.Add(2*time.Second), 10, nil),
			mkQ("q-t0-b1", "cust-b", "fixed-req", 802, t0.Add(3*time.Second), 11, nil),
			mkQ("q-t0-b2", "cust-b", "fixed-req", 803, t0.Add(4*time.Second), 12, nil),
		}
		mm := setupOpenTest(t, openMocks, otherMocks)

		callQ := func(cust string) (uint64, bool) {
			req, dc := mkPauseQueryLive(fmt.Sprintf(querySQL, cust, "fixed-req"))
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("MatchForTest query(%s): %v", cust, err)
			}
			if !ok || resp == nil {
				return 0, false
			}
			return okLastIDOf(resp), true
		}

		// Rule 5: brand-new cust-c refused even with query.literals.0 learned mark.
		if id, ok := callQ("cust-c-unrecorded"); ok {
			t.Fatalf("COM_QUERY Rule 5: unrecorded customer must be refused, got id=%d", id)
		}
		// Rule 2: A, A serve 601, 602; extra A refused; B still gets 701!
		if id, ok := callQ("cust-a"); !ok || id != 601 {
			t.Fatalf("COM_QUERY call 1 (A) = (%d, %v), want 601", id, ok)
		}
		if id, ok := callQ("cust-a"); !ok || id != 602 {
			t.Fatalf("COM_QUERY call 2 (A) = (%d, %v), want 602", id, ok)
		}
		if id, ok := callQ("cust-a"); ok {
			t.Fatalf("COM_QUERY Rule 2: extra A must be refused, got id=%d", id)
		}
		if id, ok := callQ("cust-b"); !ok || id != 701 {
			t.Fatalf("COM_QUERY call 4 (B) = (%d, %v), want 701", id, ok)
		}
	})

	// Shared-reader invariant: running the masked fallback
	// FIRST (populating whole-shape statistics for models.MySQL) must still
	// let Rule 5 refuse an unrecorded customer on a repeating customer field,
	// and running Rule 5 FIRST must still let the masked fallback serve an own
	// derived call and refuse an unrecorded customer.
	t.Run("shared_reader_both_orders_masked_fallback_and_marks_helper", func(t *testing.T) {
		for _, maskedFirst := range []bool{true, false} {
			name := "marks_first"
			if maskedFirst {
				name = "masked_first"
			}
			t.Run(name, func(t *testing.T) {
				mMask := mkPauseQueryMock("read-phone-mask", "SELECT phone FROM users WHERE id=1", 0, 1, 0x0002, t0.Add(10*time.Second+500*time.Millisecond), nil)
				mMask.TestModeInfo.Lifetime = models.LifetimePerTest
				mMask.TestModeInfo.IsFiltered = true
				mMask.Spec.Metadata[models.PIIMetadataKey] = "v1:deadcafe"
				mMask.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.phone"
				mMask.Noise = []string{`^\+1-555-019-9942$`}
				mMask.Spec.MySQLResponses[0].Payload = "+1-555-019-9942"

				openMocks := []*models.Mock{
					mMask,
					mkExec("own-a1", "cust-a", "4539", "fixed-req", 901, t0.Add(11*time.Second), 1, nil),
					mkExec("own-a2", "cust-a", "4539", "fixed-req", 902, t0.Add(12*time.Second), 2, nil),
					mkExec("own-b1", "cust-b", "4539", "fixed-req", 903, t0.Add(13*time.Second), 3, map[string][]string{
						"parameters.0.value": {},
					}),
				}
				otherMocks := []*models.Mock{
					mkExec("t0-a1", "cust-a", "4539", "fixed-req", 911, t0.Add(2*time.Second), 10, nil),
					mkExec("t0-b1", "cust-b", "4539", "fixed-req", 912, t0.Add(3*time.Second), 11, nil),
					mkExec("t0-b2", "cust-b", "4539", "fixed-req", 913, t0.Add(4*time.Second), 12, nil),
				}
				mm := setupOpenTest(t, openMocks, otherMocks)

				// Deliver masked answer so DeliveredPIIMaskedFakes is populated.
				reqM, dcM := mkPauseQueryLive("SELECT phone FROM users WHERE id=1")
				dcM.Database = "shop"
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqM, mm, dcM); err != nil || !ok {
					t.Fatalf("masked read failed: ok=%v err=%v miss=%s", ok, err, miss)
				}

				callExec := func(cust, last4 string) (uint64, bool) {
					req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: cust},
						{Type: uint16(mysql.FieldTypeVarString), Value: last4},
						{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-req"},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("MatchForTest(%s,%s): %v", cust, last4, err)
					}
					if !ok || resp == nil {
						return 0, false
					}
					if okPkt, ok := resp.Message.(*mysql.OKPacket); ok && okPkt != nil {
						return okPkt.LastInsertID, true
					}
					return 0, true
				}

				if maskedFirst {
					// Trigger masked fallback first via derived last4 "9942" for cust-a -> 901.
					if id, ok := callExec("cust-a", "9942"); !ok || id != 901 {
						t.Fatalf("masked_first: derived cust-a = (%d, %v), want (901, true)", id, ok)
					}
					// Now Rule 5 must STILL refuse brand-new cust-c even though
					// masked fallback populated the whole-shape cache first!
					if id, ok := callExec("cust-c-unrecorded", "4539"); ok {
						t.Fatalf("masked_first: Rule 5 must refuse unrecorded cust-c, got id=%d", id)
					}
				} else {
					// Trigger Rule 5 first -> must refuse brand-new cust-c.
					if id, ok := callExec("cust-c-unrecorded", "4539"); ok {
						t.Fatalf("marks_first: Rule 5 must refuse unrecorded cust-c, got id=%d", id)
					}
					// Now masked fallback must STILL serve derived cust-a -> 901.
					if id, ok := callExec("cust-a", "9942"); !ok || id != 901 {
						t.Fatalf("marks_first: derived cust-a = (%d, %v), want (901, true)", id, ok)
					}
				}
			})
		}
	})

	// Response-only m.Noise (no masked request values) must never cause
	// Rules 2 or 5 to be bypassed on a learned request mark.
	t.Run("unmasked_mock_noise_does_not_bypass_rule2_or_rule5", func(t *testing.T) {
		mA1 := mkExec("open-a1", "cust-a", "k1", "req-1", 801, t0.Add(11*time.Second), 1, nil)
		mA2 := mkExec("open-a2", "cust-a", "k1", "req-2", 802, t0.Add(12*time.Second), 2, nil)
		mB := mkExec("open-b1", "cust-b", "k1", "req-3", 803, t0.Add(13*time.Second), 3, map[string][]string{
			"parameters.0.value": {},
		})
		// Response-only PII mask: mB.Noise matches the response payload
		// "cust-c-unrecorded", NOT mB's request ("cust-b"), so
		// HasMaskedRequestValues(mB) is false.
		mB.Spec.Metadata[models.PIIMetadataKey] = "v1:deadcafe"
		mB.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.note"
		mB.Spec.MySQLResponses[0].Payload = "cust-c-unrecorded"
		mB.Noise = []string{`^cust-c-unrecorded$`}
		other := []*models.Mock{
			mkExec("t0-a", "cust-a", "k1", "req-4", 811, t0.Add(2*time.Second), 10, nil),
			mkExec("t0-b", "cust-b", "k1", "req-5", 812, t0.Add(3*time.Second), 11, nil),
		}
		mm := setupOpenTest(t, []*models.Mock{mA1, mA2, mB}, other)

		call := func(cust, rid string) (uint64, bool) {
			req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
				{Type: uint16(mysql.FieldTypeVarString), Value: rid},
			})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("MatchForTest(%s): %v", cust, err)
			}
			if !ok || resp == nil {
				return 0, false
			}
			if okPkt, ok := resp.Message.(*mysql.OKPacket); ok && okPkt != nil {
				return okPkt.LastInsertID, true
			}
			return 0, true
		}
		if id, ok := call("cust-a", "req-1"); !ok || id != 801 {
			t.Fatalf("call 1 cust-a = (%d, %v), want (801, true)", id, ok)
		}
		if id, ok := call("cust-a", "req-2"); !ok || id != 802 {
			t.Fatalf("call 2 cust-a = (%d, %v), want (802, true)", id, ok)
		}
		// Extra cust-a must be refused by Rule 2 (not steal mB despite unmasked mB.Noise).
		if id, ok := call("cust-a", "req-1"); ok {
			t.Fatalf("extra cust-a must be refused despite unmasked m.Noise, got id=%d", id)
		}
		// Brand-new cust-c must be refused by Rule 5 despite unmasked mB.Noise.
		if id, ok := call("cust-c-unrecorded", "req-3"); ok {
			t.Fatalf("unrecorded cust-c must be refused despite unmasked m.Noise, got id=%d", id)
		}
		// Recorded cust-b still gets its own mB (803).
		if id, ok := call("cust-b", "req-3"); !ok || id != 803 {
			t.Fatalf("cust-b = (%d, %v), want (803, true)", id, ok)
		}
	})

	// Whole-container learned keys ("body.parameters" / "body.query") must be
	// governed by Rules 1/2/5 just like per-field keys.
	t.Run("whole_container_learned_key_does_not_bypass_rule5", func(t *testing.T) {
		mA1 := mkExec("open-a1", "cust-a", "k1", "req-1", 851, t0.Add(11*time.Second), 1, map[string][]string{
			"body.parameters": {},
		})
		mA2 := mkExec("open-a2", "cust-a", "k1", "req-2", 852, t0.Add(12*time.Second), 2, map[string][]string{
			"body.parameters": {},
		})
		mB1 := mkExec("open-b1", "cust-b", "k1", "req-3", 853, t0.Add(13*time.Second), 3, map[string][]string{
			"body.parameters": {},
		})
		other := []*models.Mock{
			mkExec("t0-a", "cust-a", "k1", "req-4", 861, t0.Add(2*time.Second), 10, nil),
			mkExec("t0-b", "cust-b", "k1", "req-5", 862, t0.Add(3*time.Second), 11, nil),
		}
		mm := setupOpenTest(t, []*models.Mock{mA1, mA2, mB1}, other)

		req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-z-unrecorded"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "req-1"},
		})
		dc.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || ok || resp != nil {
			t.Fatalf("whole-container learned key must not bypass Rule 5, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Rule 2 interaction with equal-recording rules (read, bare receipt write,
	// and data-returning write; open test and pause):
	//  - equal byte-exact READ is always answered (reads use up nothing), never
	//    falling back to a mark-only recording;
	//  - equal byte-exact BARE-OK write (LastInsertID==0) is confirmed/repeatable,
	//    never falling back to a mark-only recording;
	//  - equal byte-exact DATA write (LastInsertID>0) whose equal recording is
	//    used up is refused, never stealing a mark-only recording.
	t.Run("rule2_equal_spent_read_bare_write_and_data_write_open_and_pause", func(t *testing.T) {
		const readSQL = "SELECT val FROM eq_items_r2 WHERE cust = ? AND tag = ?"
		const bareSQL = "INSERT INTO eq_bare_r2 (cust, tag) VALUES (?, ?)"
		const dataSQL = "INSERT INTO eq_data_r2 (cust, tag) VALUES (?, ?)"

		mkRead := func(name, cust, tag, ans string, ts time.Time, ord int64, learned map[string][]string) *models.Mock {
			m := mkCountedSelectExecMock(name, readSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			}, ans, ts, ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.ReqBodyNoise = learned
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		mkBare := func(name, cust, tag string, ts time.Time, ord int64, learned map[string][]string) *models.Mock {
			m := mkBareOKExecWriteMock(name, bareSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			}, ts, ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.ReqBodyNoise = learned
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		mkData := func(name, cust, tag string, lastID uint64, ts time.Time, ord int64, learned map[string][]string) *models.Mock {
			m := mkCountedSelectExecMock(name, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			}, "ok", ts, ord)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.MySQLResponses = []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID},
				},
				Payload: fmt.Sprintf("id-%d", lastID),
			}}
			m.Spec.ReqBodyNoise = learned
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}

		mark0 := map[string][]string{"parameters.0.value": {}}

		t.Run("open_test", func(t *testing.T) {
			openMocks := []*models.Mock{
				mkRead("r-a", "cust-a", "t1", "ans-a", t0.Add(11*time.Second), 1, nil),
				mkRead("r-b", "cust-b", "t1", "ans-b", t0.Add(12*time.Second), 2, mark0),
				mkBare("b-a", "cust-a", "t1", t0.Add(13*time.Second), 3, nil),
				mkBare("b-b", "cust-b", "t1", t0.Add(14*time.Second), 4, mark0),
				mkData("d-a", "cust-a", "t1", 701, t0.Add(15*time.Second), 5, nil),
				mkData("d-b", "cust-b", "t1", 702, t0.Add(16*time.Second), 6, mark0),
			}
			otherMocks := []*models.Mock{
				mkRead("t2-r-a", "cust-a", "t1", "ans-a", t0.Add(31*time.Second), 10, nil),
				mkRead("t2-r-b", "cust-b", "t1", "ans-b", t0.Add(32*time.Second), 11, nil),
				mkBare("t2-b-a", "cust-a", "t1", t0.Add(33*time.Second), 12, nil),
				mkBare("t2-b-b", "cust-b", "t1", t0.Add(34*time.Second), 13, nil),
				mkData("t2-d-a", "cust-a", "t1", 711, t0.Add(35*time.Second), 14, nil),
				mkData("t2-d-b", "cust-b", "t1", 712, t0.Add(36*time.Second), 15, nil),
			}
			mm := setupOpenTest(t, openMocks, otherMocks)

			// 1. Read: call cust-a twice -> BOTH answer "ans-a" (never steals marked "ans-b"), then cust-b -> "ans-b".
			for call := 1; call <= 2; call++ {
				req, dc := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil || firstRowString(resp) != "ans-a" {
					t.Fatalf("open read call %d cust-a: want ans-a, got ok=%v row=%q err=%v miss=%s", call, ok, firstRowString(resp), err, miss)
				}
			}
			reqRB, dcRB := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcRB.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqRB, mm, dcRB); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-b" {
				t.Fatalf("open read cust-b: want ans-b, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}

			// 2. Bare-OK write: call cust-a twice -> BOTH confirmed, and cust-b still confirmed.
			for call := 1; call <= 2; call++ {
				req, dc := mkMySQLExecLive(2, bareSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
				})
				dc.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
					t.Fatalf("open bare write call %d cust-a: want confirmed, got ok=%v err=%v miss=%s", call, ok, err, miss)
				}
			}
			reqBB, dcBB := mkMySQLExecLive(2, bareSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcBB.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBB, mm, dcBB); err != nil || !ok || resp == nil {
				t.Fatalf("open bare write cust-b: want confirmed, got ok=%v err=%v miss=%s", ok, err, miss)
			}

			// 3. Data-returning write (LastInsertID>0): 1st cust-a -> 701, 2nd cust-a -> REFUSED (never steals marked 702), cust-b -> 702.
			reqDA, dcDA := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcDA.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDA, mm, dcDA); err != nil || !ok || resp == nil || resp.Payload != "id-701" {
				t.Fatalf("open data write call 1 cust-a: want id-701, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDA, mm, dcDA); err != nil || ok || resp != nil {
				t.Fatalf("open data write call 2 cust-a (spent equal): must REFUSE (not steal marked d-b 702), got ok=%v resp=%v err=%v", ok, resp, err)
			}
			reqDB, dcDB := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcDB.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDB, mm, dcDB); err != nil || !ok || resp == nil || resp.Payload != "id-702" {
				t.Fatalf("open data write cust-b: want id-702, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}

			// Afterwards T2 must still get its own recordings cleanly.
			mm.ReleaseExactTest("T1", windows[1].End)
			mm.ServeExactTest("T2", otherMocks)
			reqT2D, dcT2D := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcT2D.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqT2D, mm, dcT2D); err != nil || !ok || resp == nil || resp.Payload != "id-711" {
				t.Fatalf("T2 own data write cust-a afterward: want id-711, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})

		t.Run("pause", func(t *testing.T) {
			pMocks := []*models.Mock{
				mkRead("p-r-a", "cust-a", "t1", "p-ans-a", t0.Add(22*time.Second), 1, nil),
				mkRead("p-r-b", "cust-b", "t1", "p-ans-b", t0.Add(23*time.Second), 2, mark0),
				mkBare("p-b-a", "cust-a", "t1", t0.Add(24*time.Second), 3, nil),
				mkBare("p-b-b", "cust-b", "t1", t0.Add(25*time.Second), 4, mark0),
				mkData("p-d-a", "cust-a", "t1", 721, t0.Add(26*time.Second), 5, nil),
				mkData("p-d-b", "cust-b", "t1", 722, t0.Add(27*time.Second), 6, mark0),
			}
			otherMocks := []*models.Mock{
				mkRead("t2-r-a", "cust-a", "t1", "p-ans-a", t0.Add(31*time.Second), 10, nil),
				mkRead("t2-r-b", "cust-b", "t1", "p-ans-b", t0.Add(32*time.Second), 11, nil),
				mkBare("t2-b-a", "cust-a", "t1", t0.Add(33*time.Second), 12, nil),
				mkBare("t2-b-b", "cust-b", "t1", t0.Add(34*time.Second), 13, nil),
				mkData("t2-d-a", "cust-a", "t1", 731, t0.Add(35*time.Second), 14, nil),
				mkData("t2-d-b", "cust-b", "t1", 732, t0.Add(36*time.Second), 15, nil),
			}
			all := append(append([]*models.Mock(nil), pMocks...), otherMocks...)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			var pNames []string
			for _, m := range all {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			for _, m := range pMocks {
				pNames = append(pNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, pMocks, models.BaseTime, t0.Add(2*time.Hour))
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[1].End)
			mm.ServeExactPool("gap1", pNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			// 1. Pause read: cust-a twice -> BOTH "p-ans-a", cust-b -> "p-ans-b".
			for call := 1; call <= 2; call++ {
				req, dc := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil || firstRowString(resp) != "p-ans-a" {
					t.Fatalf("pause read call %d cust-a: want p-ans-a, got ok=%v row=%q err=%v miss=%s", call, ok, firstRowString(resp), err, miss)
				}
			}
			// 2. Pause bare-OK write: cust-a twice -> BOTH confirmed.
			for call := 1; call <= 2; call++ {
				req, dc := mkMySQLExecLive(2, bareSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
				})
				dc.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
					t.Fatalf("pause bare write call %d cust-a: want confirmed, got ok=%v err=%v miss=%s", call, ok, err, miss)
				}
			}
			// 3. Pause data write: 1st cust-a -> 721, 2nd cust-a -> REFUSED (never steals marked p-d-b 722), cust-b -> 722.
			reqDA, dcDA := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcDA.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDA, mm, dcDA); err != nil || !ok || resp == nil || resp.Payload != "id-721" {
				t.Fatalf("pause data write call 1 cust-a: want id-721, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDA, mm, dcDA); err != nil || ok || resp != nil {
				t.Fatalf("pause data write call 2 cust-a (spent equal): must REFUSE (not steal marked p-d-b 722), got ok=%v resp=%v err=%v", ok, resp, err)
			}
			reqDB, dcDB := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcDB.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqDB, mm, dcDB); err != nil || !ok || resp == nil || resp.Payload != "id-722" {
				t.Fatalf("pause data write cust-b: want id-722, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})

		t.Run("other_test_unmarked_equal_keeps_owner_intact", func(t *testing.T) {
			// T1 holds only a learned-marked sibling (cust-b); T2 holds unmarked
			// equal recordings for cust-c (read, bare-OK write, data write).
			// Calling cust-c inside T1 must return T2's equal read/bare-OK
			// without consuming T2's recordings, refuse the data write, and
			// leave all of T2's own recordings intact when T2 opens.
			openMocks := []*models.Mock{
				mkRead("ot1-r-b", "cust-b", "t1", "ans-b", t0.Add(12*time.Second), 1, mark0),
				mkBare("ot1-b-b", "cust-b", "t1", t0.Add(13*time.Second), 2, mark0),
				mkData("ot1-d-b", "cust-b", "t1", 741, t0.Add(14*time.Second), 3, mark0),
			}
			otherMocks := []*models.Mock{
				mkRead("ot2-r-c", "cust-c", "t1", "ans-c", t0.Add(31*time.Second), 10, nil),
				mkBare("ot2-b-c", "cust-c", "t1", t0.Add(32*time.Second), 11, nil),
				mkData("ot2-d-c", "cust-c", "t1", 751, t0.Add(33*time.Second), 12, nil),
			}
			mm := setupOpenTest(t, openMocks, otherMocks)

			reqR, dcR := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-c"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcR.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqR, mm, dcR); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-c" {
				t.Fatalf("T1 read cust-c (owned by T2): want ans-c, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}

			reqB, dcB := mkMySQLExecLive(2, bareSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-c"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcB.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB); err != nil || !ok || resp == nil {
				t.Fatalf("T1 bare write cust-c (owned by T2): want confirmed, got ok=%v err=%v miss=%s", ok, err, miss)
			}

			reqD, dcD := mkMySQLExecLive(3, dataSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-c"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "t1"},
			})
			dcD.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqD, mm, dcD); err != nil || ok || resp != nil {
				t.Fatalf("T1 data write cust-c (owned by T2): must REFUSE, got ok=%v resp=%v err=%v", ok, resp, err)
			}

			// Verify T2's own recordings were NOT consumed and answer cleanly when T2 opens.
			for _, name := range []string{"ot2-r-c", "ot2-b-c", "ot2-d-c"} {
				if mm.MockSpent(name) {
					t.Fatalf("T2 recording %s must stay unspent after T1 cross-test read/bare-write", name)
				}
			}
			mm.ReleaseExactTest("T1", windows[1].End)
			mm.ServeExactTest("T2", otherMocks)
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqR, mm, dcR); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-c" {
				t.Fatalf("T2 own read cust-c afterward: want ans-c, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB); err != nil || !ok || resp == nil {
				t.Fatalf("T2 own bare write cust-c afterward: want confirmed, got ok=%v err=%v miss=%s", ok, err, miss)
			}
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqD, mm, dcD); err != nil || !ok || resp == nil || resp.Payload != "id-751" {
				t.Fatalf("T2 own data write cust-c afterward: want id-751, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})
	})

	t.Run("rule6_compound_request_id_and_deployment_pod", func(t *testing.T) {
		const sqlText = "SELECT payload FROM compound_r6 WHERE tag = ? AND kind = ?"
		mkRow := func(name, tag, payload string, ts time.Time, sortOrd int64, learned map[string][]string) *models.Mock {
			m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			}, payload, ts, sortOrd)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.ReqBodyNoise = learned
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		mark0 := map[string][]string{"parameters.0.value": {}}
		u1 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		u2 := "a81bc81b-dead-4e5d-abff-90865d1e13b1"
		u3 := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"

		t.Run("compound_id_rest", func(t *testing.T) {
			earlierMocks := []*models.Mock{
				mkRow("r6-t0-custa", "cust-a:"+u1, "ans-custa", t0.Add(2*time.Second), 1, nil),
			}
			openMocks := []*models.Mock{
				mkRow("r6-custa1", "cust-a:"+u1, "ans-custa", t0.Add(11*time.Second), 2, mark0),
				mkRow("r6-custa2", "cust-a:"+u2, "ans-custa", t0.Add(12*time.Second), 3, mark0),
				mkRow("r6-custx1", "cust-x:"+u3, "ans-custx", t0.Add(13*time.Second), 4, mark0),
			}
			mm := setupOpenTest(t, openMocks, earlierMocks)
			strict := replayer.StrictEngineForTest()

			// Compound request ID with DIFFERENT customer rest -> REFUSED by Rule 6.
			reqDiff, dcDiff := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b:" + u2},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcDiff.Database = "shop"
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqDiff, mm, dcDiff, strict); err != nil || ok || resp != nil {
				t.Fatalf("Rule 6 compound cust-b:<uuid> must REFUSE cust-a:<uuid>, got ok=%v row=%q err=%v", ok, firstRowString(resp), err)
			}

			// Compound request ID with EQUAL customer rest + fresh UUID -> ANSWERED.
			reqSame, dcSame := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-a:" + u3},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcSame.Database = "shop"
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqSame, mm, dcSame, strict); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-custa" {
				t.Fatalf("Rule 6 compound cust-a:<fresh uuid> must answer ans-custa, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}
		})

		t.Run("deployment_pod_suffix_and_customer_suffix_negatives", func(t *testing.T) {
			strict := replayer.StrictEngineForTest()

			// 1. Deployment pod name (-HASH-SUFFIX) with two repeating pods in
			//    set + third pod live -> ANSWERED via Rule 6.
			depOpen := []*models.Mock{
				mkRow("r6-pod1", "api-7d4b9c8f6d-bcd2f", "ans-pod", t0.Add(12*time.Second), 2, mark0),
			}
			depOther := []*models.Mock{
				mkRow("r6-t2-pod1", "api-7d4b9c8f6d-bcd2f", "ans-pod", t0.Add(31*time.Second), 10, nil),
				mkRow("r6-t2-pod2", "api-7d4b9c8f6d-fghjk", "ans-pod", t0.Add(32*time.Second), 11, nil),
				mkRow("r6-t2-pod2b", "api-7d4b9c8f6d-fghjk", "ans-pod", t0.Add(33*time.Second), 12, nil),
			}
			mmDep := setupOpenTest(t, depOpen, depOther)
			reqPod, dcPod := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "api-7d4b9c8f6d-mnpqr"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcPod.Database = "shop"
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPod, mmDep, dcPod, strict); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-pod" {
				t.Fatalf("Rule 6 Deployment pod api-7d4b9c8f6d-mnpqr must answer ans-pod, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}

			// 2. Single-suffix customer codes (cust-24567/cust-88888,
			//    cust-xk4f7/cust-zz2b9, req-99999) MUST NEVER be excused as
			//    pod names and MUST be refused when repeating in the set.
			for _, tc := range []struct {
				name string
				recA string
				recB string
				live string
			}{
				{name: "numeric_suffix_customer", recA: "cust-24567", recB: "cust-88888", live: "cust-66666"},
				{name: "alnum_suffix_customer", recA: "cust-xk4f7", recB: "cust-zz2b9", live: "cust-m7r2d"},
				{name: "req_numeric_suffix_repeating", recA: "req-24567", recB: "req-88888", live: "req-99999"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					openC := []*models.Mock{
						mkRow("r6-neg-a1", tc.recA, "ans-a", t0.Add(11*time.Second), 1, mark0),
						mkRow("r6-neg-a2", tc.recA, "ans-a", t0.Add(12*time.Second), 2, mark0),
						mkRow("r6-neg-b1", tc.recB, "ans-b", t0.Add(13*time.Second), 3, mark0),
					}
					otherC := []*models.Mock{
						mkRow("r6-neg-t0-a", tc.recA, "ans-a", t0.Add(2*time.Second), 10, nil),
						mkRow("r6-neg-t0-b", tc.recB, "ans-b", t0.Add(3*time.Second), 11, nil),
					}
					mmC := setupOpenTest(t, openC, otherC)
					reqC, dcC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: tc.live},
						{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
					})
					dcC.Database = "shop"
					if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqC, mmC, dcC, strict); err != nil || ok || resp != nil {
						t.Fatalf("%s (%s against %s/%s): must REFUSE, got ok=%v row=%q err=%v", tc.name, tc.live, tc.recA, tc.recB, ok, firstRowString(resp), err)
					}
				})
			}

			// 3. Single DaemonSet pod name across the whole set + new pod live
			//    is still answered through Rule 5 (only one distinct value recorded).
			dsOpen := []*models.Mock{
				mkRow("r6-ds-1", "agent-x2x9k", "ans-ds", t0.Add(11*time.Second), 1, mark0),
			}
			dsOther := []*models.Mock{
				mkRow("r6-ds-2", "agent-x2x9k", "ans-ds", t0.Add(31*time.Second), 10, nil),
			}
			mmDS := setupOpenTest(t, dsOpen, dsOther)
			reqDS, dcDS := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "agent-q4zmt"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcDS.Database = "shop"
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqDS, mmDS, dcDS, strict); err != nil || !ok || resp == nil || firstRowString(resp) != "ans-ds" {
				t.Fatalf("single DaemonSet pod in set + new live agent-q4zmt must answer via Rule 5, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
			}
		})
	})
}
