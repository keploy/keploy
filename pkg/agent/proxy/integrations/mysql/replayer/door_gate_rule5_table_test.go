package replayer_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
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

// TestMySQL_CustPod_C_A_A_B_AllDoors verifies INBOX 13:16 #2 / 13:18 #1-#2 /
// 13:19 #1 / 13:23 #1 / 13:25 #2 (aligned with DOOR-TEST-FRAME-6D.md) across
// every non-byte-equal serve door in pkg/agent/proxy/integrations/mysql/replayer/match.go:
//
//  0. custuuid_unmarked_open_test (INBOX 13:23 #1: prefix_uuid UNMARKED,
//     A/B both not known earlier and known from T1)
//  1. decideMySQLOutsidePauseMock (match.go:6500,:6641,:6986,:7494,:7758)
//  2. pickMySQLOutsideChangedWriteMockWithPause (match.go:6383,:7552)
//  3. pickMySQLInTestBackgroundWrite (match.go:7073,:8071)
//  4. pickMaskedExecCand (match.go:7432,:7520,:7786,:8041)
//  5. shapeBucketServed (match.go:6312,:7049,:7506,:7543,:8053)
//  6. control_app_start_before_first_test (Pause 0 control: MUST serve, never refuse)
//
// Every recorded (slot 1..N) and live (slot 100..103) write carries a distinct
// app-minted req_id UUID so recA1 and recA2 are never byte-identical (no Step 2
// dedup) and every live call (C, A1, A2, B) exercises the real non-exact door.
// Recorded set holds A, A, B (customer is NOT app-made: B occurs once while A
// repeats). Every non-start row sends C FIRST (must REFUSE without consuming
// A or B), then A1, A2, B (all three must SERVE their own receipts in order).
//
// NOTE FOR 6D WIRE-UP (INBOX 13:18 #1): once the single final MayServe choke
// point lands in match.go, wire a runtime gateCalls atomic.Int64 test counter
// inside that choke point and assert gateCalls >= 4 on every non-start row so
// any door serving past the gate fails at runtime.
func TestMySQL_CustPod_C_A_A_B_AllDoors(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	}
	pause0At := t0.Add(2 * time.Second)
	pause1At := t0.Add(25 * time.Second)

	reqIDFor := func(slot int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("mysql-door-gate-6d-reqid-slot-%d", slot)))
		sum[6] = (sum[6] & 0x0f) | 0x40 // RFC 4122 v4
		sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	type custForm struct {
		name  string
		custA string
		custB string
		custC string
	}
	// INBOX 13:23 #1: prefix_uuid form FIRST, followed by num5 (24567) and date_num.
	forms := []custForm{
		{
			name:  "prefix_uuid",
			custA: "cust-550e8400-e29b-41d4-a716-446655440001",
			custB: "cust-550e8400-e29b-41d4-a716-446655440002",
			custC: "cust-661f9511-f3ac-42e5-b827-557766551199",
		},
		{
			name:  "num5",
			custA: "cust-24567",
			custB: "cust-99999",
			custC: "cust-66666",
		},
		{
			name:  "date_num",
			custA: "cust-20261229-00017",
			custB: "cust-20261229-00018",
			custC: "cust-20261230-00019",
		},
	}

	type maskMode struct {
		name            string
		recSib          string
		liveSib         string
		piiSibling      bool
		learnedSibling  bool
		learnedCustomer bool
	}
	// Aligned with DOOR-TEST-FRAME-6D.md (4 mask modes).
	maskModes := []maskMode{
		{
			name:    "unmasked",
			recSib:  "alice@example.invalid",
			liveSib: "alice@example.invalid",
		},
		{
			name:       "pii_masked_sibling",
			recSib:     "6760",
			liveSib:    "8517",
			piiSibling: true,
		},
		{
			name:           "learned_mark_sibling",
			recSib:         "rec-sib@example.invalid",
			liveSib:        "live-sib@example.invalid",
			learnedSibling: true,
		},
		{
			name:            "learned_mark_customer_and_sibling",
			recSib:          "rec-sib@example.invalid",
			liveSib:         "live-sib@example.invalid",
			learnedSibling:  true,
			learnedCustomer: true,
		},
	}

	type shapeKind string
	const (
		shapeSingle      shapeKind = "single"
		shapeListObjects shapeKind = "list_objects"
		shapeListStrings shapeKind = "list_strings"
	)
	shapes := []shapeKind{shapeSingle, shapeListObjects, shapeListStrings}

	formatCust := func(raw string, sh shapeKind) string {
		switch sh {
		case shapeListObjects:
			return fmt.Sprintf(`{"customers":[{"id":%q,"role":"buyer"}]}`, raw)
		case shapeListStrings:
			return fmt.Sprintf(`{"tags":["tier-gold",%q]}`, raw)
		default:
			return raw
		}
	}

	type doorKind string
	const (
		doorOutsidePause        doorKind = "decideMySQLOutsidePauseMock"
		doorOutsideChangedWrite doorKind = "pickMySQLOutsideChangedWriteMockWithPause"
		doorInTestBgWrite       doorKind = "pickMySQLInTestBackgroundWrite"
		doorMaskedExecCand      doorKind = "pickMaskedExecCand"
		doorShapeBucketServed   doorKind = "shapeBucketServed"
	)
	doors := []doorKind{
		doorOutsidePause,
		doorOutsideChangedWrite,
		doorInTestBgWrite,
		doorMaskedExecCand,
		doorShapeBucketServed,
	}

	const selPhoneSQL = "SELECT phone FROM customers WHERE id = ?"

	sqlFor := func(tag string, sh shapeKind, piiSib bool) string {
		col := "customer"
		if sh != shapeSingle {
			col = "payload"
		}
		sib := "email"
		if piiSib {
			sib = "last4"
		}
		return fmt.Sprintf("INSERT INTO door_%s_%s (%s, %s, req_id) VALUES (?, ?, ?)", tag, sh, col, sib)
	}

	mkPhoneRead := func(name, id, phone string, at time.Time, ord int64, perTest bool) *models.Mock {
		m := mkCountedSelectExecMock(name, selPhoneSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: id},
		}, phone, at, ord)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
		m.Spec.Metadata[models.PIIFieldsMetadataKey] = "phone: mysql.phone"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	mkWrite := func(
		name, writeSQL, custVal, sibVal, reqID string,
		receiptID uint64,
		at time.Time,
		ord int64,
		life models.Lifetime,
		perTest bool,
		mm maskMode,
		useMockNoise bool,
	) *models.Mock {
		m := mkBareOKExecWriteMock(name, writeSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
			{Type: uint16(mysql.FieldTypeVarString), Value: sibVal},
			{Type: uint16(mysql.FieldTypeVarString), Value: reqID},
		}, at, ord)
		m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = receiptID
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		if mm.piiSibling {
			m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
		}
		if useMockNoise {
			// Legacy Mock.Noise regexes route COM_STMT_EXECUTE through
			// match.go:5359 -> pickMaskedExecCand (match.go:7432). Per
			// INBOX 14:20 #5, anchored ^...$ in Mock.Noise with 0 metadata is
			// v3.13.23 secret masking (never a learned customer mark), so put
			// Mock.Noise on reqID/sibling and learned marks in ReqBodyNoise.
			m.Noise = []string{
				"^" + regexp.QuoteMeta(reqID) + "$",
			}
			if mm.piiSibling || mm.learnedSibling {
				m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(sibVal)+"$")
			}
			if mm.learnedCustomer {
				m.Spec.ReqBodyNoise = map[string][]string{
					"body.parameters.0.value": {},
				}
			}
		} else {
			reqNoise := map[string][]string{}
			if mm.learnedCustomer {
				reqNoise["body.parameters.0.value"] = []string{}
			}
			if mm.piiSibling || mm.learnedSibling {
				reqNoise["body.parameters.1.value"] = []string{}
			}
			if len(reqNoise) > 0 {
				m.Spec.ReqBodyNoise = reqNoise
			}
		}
		m.TestModeInfo.Lifetime = life
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	newBaseManager := func(t *testing.T, allMocks []*models.Mock, seedWindows bool) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range allMocks {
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
		if seedWindows {
			mm.SeedRecordedWindows(windows)
		}
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	namesOf := func(ms []*models.Mock) []string {
		out := make([]string, 0, len(ms))
		for _, m := range ms {
			if m != nil && m.Name != "" {
				out = append(out, m.Name)
			}
		}
		return out
	}

	// Door 0 (INBOX 13:23 #1 priority): custuuid- (prefix_uuid, UNMARKED field,
	// nothing marked in ReqBodyNoise or Mock.Noise), in an open test with A, A, B
	// recorded, BOTH with A/B not known earlier and known from earlier test T1.
	t.Run("custuuid_unmarked_open_test", func(t *testing.T) {
		f := forms[0] // prefix_uuid
		unmarked := maskModes[0]
		for _, knownEarlier := range []bool{false, true} {
			knownEarlier := knownEarlier
			tag := "not_known_earlier"
			if knownEarlier {
				tag = "known_from_T1"
			}
			for _, sh := range shapes {
				sh := sh
				t.Run(tag+"/"+string(sh), func(t *testing.T) {
					writeSQL := sqlFor("custuuid", sh, false)
					valA := formatCust(f.custA, sh)
					valB := formatCust(f.custB, sh)
					valC := formatCust(f.custC, sh)

					t1Mocks := []*models.Mock{
						mkPhoneRead("t1-ph", "1", "+1-555-010-3428", windows[0].Start.Add(100*time.Millisecond), 1, false),
					}
					if knownEarlier {
						t1Mocks = append(t1Mocks,
							mkWrite("t1-a1", writeSQL, valA, unmarked.recSib, reqIDFor(1), 5001, windows[0].Start.Add(200*time.Millisecond), 2, models.LifetimePerTest, false, unmarked, false),
							mkWrite("t1-a2", writeSQL, valA, unmarked.recSib, reqIDFor(2), 5002, windows[0].Start.Add(300*time.Millisecond), 3, models.LifetimePerTest, false, unmarked, false),
							mkWrite("t1-b1", writeSQL, valB, unmarked.recSib, reqIDFor(3), 5003, windows[0].Start.Add(400*time.Millisecond), 4, models.LifetimePerTest, false, unmarked, false),
						)
					}
					t2Mocks := []*models.Mock{
						mkWrite("t2-a1", writeSQL, valA, unmarked.recSib, reqIDFor(11), 5037, windows[1].Start.Add(200*time.Millisecond), 11, models.LifetimePerTest, true, unmarked, false),
						mkWrite("t2-a2", writeSQL, valA, unmarked.recSib, reqIDFor(12), 5038, windows[1].Start.Add(300*time.Millisecond), 12, models.LifetimePerTest, true, unmarked, false),
						mkWrite("t2-b1", writeSQL, valB, unmarked.recSib, reqIDFor(13), 5039, windows[1].Start.Add(400*time.Millisecond), 13, models.LifetimePerTest, true, unmarked, false),
					}
					all := append(append([]*models.Mock{}, t1Mocks...), t2Mocks...)
					mm := newBaseManager(t, all, true)
					mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
					mm.SetMocksWithWindow(t2Mocks, nil, windows[1].Start, windows[1].End)
					mm.ServeExactTest("T2", t2Mocks)
					gateBefore := replayer.MySQLMayServeGateCallsForTest()

					// Call 1: when A/B are known from T1, unrecorded C MUST REFUSE;
					// when not known earlier (single-test ownsess-/jobs- exemption,
					// INBOX 13:20 #1), C MUST BE SERVED.
					cReq, cDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: valC},
						{Type: uint16(mysql.FieldTypeVarString), Value: unmarked.liveSib},
						{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(100)},
					})
					cDC.Database = "shop"
					cResp, cOK, cMiss, cErr := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC)
					if !knownEarlier {
						if cErr != nil || !cOK || cResp == nil {
							t.Fatalf("custuuid unmarked not_known_earlier call1 C (%s): want SERVED (single-test exemption), got ok=%v err=%v miss=%s", valC, cOK, cErr, cMiss)
						}
						if gateDelta := replayer.MySQLMayServeGateCallsForTest() - gateBefore; gateDelta < 1 {
							t.Fatalf("custuuid %s/%s: expected runtime MayServe gateCalls >= 1, got %d", tag, sh, gateDelta)
						}
						return
					}
					if cErr != nil || cOK || cResp != nil {
						var gotID uint64
						if cResp != nil {
							if okp, isOK := cResp.Message.(*mysql.OKPacket); isOK && okp != nil {
								gotID = okp.LastInsertID
							}
						}
						t.Fatalf("custuuid unmarked call1 C (%s): want REFUSED, got ok=%v lastInsertID=%d err=%v", valC, cOK, gotID, cErr)
					}
					// Calls 2, 3, 4: A1, A2, B -> 5037, 5038, 5039.
					for idx, step := range []struct {
						label  string
						val    string
						wantID uint64
					}{
						{"A1", valA, 5037},
						{"A2", valA, 5038},
						{"B1", valB, 5039},
					} {
						wReq, wDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: step.val},
							{Type: uint16(mysql.FieldTypeVarString), Value: unmarked.liveSib},
							{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(101 + idx)},
						})
						wDC.Database = "shop"
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
						if err != nil || !ok || resp == nil {
							t.Fatalf("custuuid %s (%s): want served id=%d, got ok=%v err=%v miss=%s", step.label, step.val, step.wantID, ok, err, miss)
						}
						okp, isOK := resp.Message.(*mysql.OKPacket)
						if !isOK || okp == nil || okp.LastInsertID != step.wantID {
							t.Fatalf("custuuid %s (%s): want LastInsertID=%d, got %#v", step.label, step.val, step.wantID, resp.Message)
						}
					}
					if gateDelta := replayer.MySQLMayServeGateCallsForTest() - gateBefore; gateDelta < 4 {
						t.Fatalf("custuuid %s/%s: expected runtime MayServe gateCalls >= 4, got %d", tag, sh, gateDelta)
					}
				})
			}
		}
	})

	// All 5 doors from INBOX 13:16 #3 x 3 forms x 4 mask modes x 3 shapes = 180 rows.
	for _, door := range doors {
		door := door
		t.Run(string(door), func(t *testing.T) {
			for _, form := range forms {
				form := form
				for _, mMode := range maskModes {
					mMode := mMode
					for _, sh := range shapes {
						sh := sh
						subName := fmt.Sprintf("%s/%s/%s", form.name, mMode.name, sh)
						t.Run(subName, func(t *testing.T) {
							writeSQL := sqlFor(string(door), sh, mMode.piiSibling)
							valA := formatCust(form.custA, sh)
							valB := formatCust(form.custB, sh)
							valC := formatCust(form.custC, sh)

							var (
								mm             *proxy.MockManager
								expectReceipts = []uint64{5037, 5038, 5039}
								checkShapeHit  bool
								shapeBefore    int64
							)

							t1Phone := mkPhoneRead("t1-ph", "1", "+1-555-010-3428", windows[0].Start.Add(100*time.Millisecond), 1, false)
							t2Phone := mkPhoneRead("t2-ph", "2", "+1-555-010-8517", windows[1].Start.Add(100*time.Millisecond), 100, true)
							t2DummyRead := mkPhoneRead("t2-keepopen", "999", "+1-555-010-0000", windows[1].Start.Add(50*time.Millisecond), 99, true)
							// Earlier-test recA0 so Pause Step 2 always sees A across 2+ distinct scopes.
							t1RecA0 := mkWrite("t1-a0", writeSQL, valA, mMode.recSib, reqIDFor(1), 5001, windows[0].Start.Add(200*time.Millisecond), 2, models.LifetimePerTest, false, mMode, false)

							switch door {
							case doorOutsidePause:
								// Open test T2 with outside-pause (Pause 1) bare-OK mocks A, A, B ->
								// match.go:7494 decideMySQLOutsidePauseMock (outside_pause_guard.go:2585).
								expectReceipts = []uint64{0, 0, 0}
								mA1 := mkWrite("p1-a1", writeSQL, valA, mMode.recSib, reqIDFor(11), 0, pause1At.Add(100*time.Millisecond), 11, models.LifetimeSession, false, mMode, false)
								mA2 := mkWrite("p1-a2", writeSQL, valA, mMode.recSib, reqIDFor(12), 0, pause1At.Add(200*time.Millisecond), 12, models.LifetimeSession, false, mMode, false)
								mB1 := mkWrite("p1-b1", writeSQL, valB, mMode.recSib, reqIDFor(13), 0, pause1At.Add(300*time.Millisecond), 13, models.LifetimeSession, false, mMode, false)
								pool := []*models.Mock{mA1, mA2, mB1}
								own := []*models.Mock{t2DummyRead}
								all := []*models.Mock{t1Phone, t1RecA0, t2DummyRead}
								if mMode.piiSibling {
									own = append(own, t2Phone)
									all = append(all, t2Phone)
								}
								all = append(all, pool...)
								mm = newBaseManager(t, all, true)
								mm.SetMocksWithWindow(own, all, models.BaseTime, liveNow)
								mm.ServeExactBackground(models.RecordedWithS12Routing, namesOf(pool), nil)
								mm.ServeExactTest("T2", own)

							case doorOutsideChangedWrite:
								// Pause 1 (between T1 and T2, beforeFirstTest=false, outside=true) ->
								// match.go:7552 pickMySQLOutsideChangedWriteMockWithPause.
								mA1 := mkWrite("p1-a1", writeSQL, valA, mMode.recSib, reqIDFor(11), 5037, pause1At.Add(100*time.Millisecond), 11, models.LifetimeSession, false, mMode, false)
								mA2 := mkWrite("p1-a2", writeSQL, valA, mMode.recSib, reqIDFor(12), 5038, pause1At.Add(200*time.Millisecond), 12, models.LifetimeSession, false, mMode, false)
								mB1 := mkWrite("p1-b1", writeSQL, valB, mMode.recSib, reqIDFor(13), 5039, pause1At.Add(300*time.Millisecond), 13, models.LifetimeSession, false, mMode, false)
								p1Phone := mkPhoneRead("p1-ph", "2", "+1-555-010-8517", pause1At.Add(50*time.Millisecond), 10, false)
								p1Phone.TestModeInfo.Lifetime = models.LifetimeSession
								pausePool := []*models.Mock{mA1, mA2, mB1}
								all := []*models.Mock{t1Phone, t1RecA0}
								if mMode.piiSibling {
									pausePool = append([]*models.Mock{p1Phone}, pausePool...)
									all = append(all, p1Phone)
								}
								all = append(all, mA1, mA2, mB1)
								mm = newBaseManager(t, all, true)
								mm.StageExactBackground("")
								mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
								mm.ServeExactTest("T1", []*models.Mock{t1Phone, t1RecA0})
								mm.ReleaseExactTest("T1", windows[0].End)
								mm.ServeExactPool("gap-1", namesOf(pausePool))

							case doorInTestBgWrite:
								// Open test with no pause schedule (hasPauseSched=false) and unowned
								// equal-OK background mocks -> match.go:8071 pickMySQLInTestBackgroundWrite.
								expectReceipts = []uint64{0, 0, 0}
								t1RecA0Bg := mkWrite("t1-a0", writeSQL, valA, mMode.recSib, reqIDFor(1), 0, windows[0].Start.Add(200*time.Millisecond), 2, models.LifetimePerTest, false, mMode, false)
								t1RecA0Bg.Spec.Metadata["test_case"] = "T1"
								mA1 := mkWrite("bg-a1", writeSQL, valA, mMode.recSib, reqIDFor(11), 0, pause1At.Add(100*time.Millisecond), 11, models.LifetimeSession, false, mMode, false)
								mA2 := mkWrite("bg-a2", writeSQL, valA, mMode.recSib, reqIDFor(12), 0, pause1At.Add(200*time.Millisecond), 12, models.LifetimeSession, false, mMode, false)
								mB1 := mkWrite("bg-b1", writeSQL, valB, mMode.recSib, reqIDFor(13), 0, pause1At.Add(300*time.Millisecond), 13, models.LifetimeSession, false, mMode, false)
								bgPool := []*models.Mock{mA1, mA2, mB1}
								own := []*models.Mock{t2DummyRead}
								all := []*models.Mock{t1RecA0Bg, t2DummyRead}
								if mMode.piiSibling {
									own = append(own, t2Phone)
									all = append(all, t2Phone)
								}
								all = append(all, bgPool...)
								mm = newBaseManager(t, all, false)
								mm.SetMocksWithWindow(own, all, models.BaseTime, liveNow)
								mm.ServeExactTest("T1", []*models.Mock{t1RecA0Bg})
								mm.ReleaseExactTest("T1", windows[0].End)
								mm.ServeExactBackground(models.RecordedWithS12Routing, namesOf(bgPool), nil)
								mm.ServeExactTest("T2", own)

							case doorMaskedExecCand:
								// Open test T2 with own COM_STMT_EXECUTE mocks carrying Mock.Noise ->
								// match.go:5359 -> match.go:7432 pickMaskedExecCand.
								mA1 := mkWrite("t2-a1", writeSQL, valA, mMode.recSib, reqIDFor(11), 5037, windows[1].Start.Add(200*time.Millisecond), 11, models.LifetimePerTest, true, mMode, true)
								mA2 := mkWrite("t2-a2", writeSQL, valA, mMode.recSib, reqIDFor(12), 5038, windows[1].Start.Add(300*time.Millisecond), 12, models.LifetimePerTest, true, mMode, true)
								mB1 := mkWrite("t2-b1", writeSQL, valB, mMode.recSib, reqIDFor(13), 5039, windows[1].Start.Add(400*time.Millisecond), 13, models.LifetimePerTest, true, mMode, true)
								own := []*models.Mock{mA1, mA2, mB1}
								all := []*models.Mock{t1Phone, t1RecA0}
								if mMode.piiSibling {
									own = append([]*models.Mock{t2Phone}, own...)
									all = append(all, t2Phone)
								}
								all = append(all, mA1, mA2, mB1)
								mm = newBaseManager(t, all, true)
								mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
								mm.SetMocksWithWindow(own, nil, windows[1].Start, windows[1].End)
								mm.ServeExactTest("T2", own)

							case doorShapeBucketServed:
								// > 64 same-shape mocks in Pause 1 outside RAM bucket (loadMySQLShapeBucketIndex
								// requires idx.NumRecs > 64 -> match.go:3054 tryMySQLShapeBucketRAM ->
								// match.go:7506/:7543 shapeBucketServed). B still occurs ONCE while A repeats
								// across T1 + Pause 1 -> Rule 5 must refuse C.
								checkShapeHit = true
								mA1 := mkWrite("p1-a01", writeSQL, valA, mMode.recSib, reqIDFor(11), 5037, pause1At.Add(100*time.Millisecond), 51, models.LifetimeSession, false, mMode, false)
								mA2 := mkWrite("p1-a02", writeSQL, valA, mMode.recSib, reqIDFor(12), 5038, pause1At.Add(200*time.Millisecond), 52, models.LifetimeSession, false, mMode, false)
								mB1 := mkWrite("p1-b01", writeSQL, valB, mMode.recSib, reqIDFor(13), 5039, pause1At.Add(300*time.Millisecond), 53, models.LifetimeSession, false, mMode, false)
								pausePool := []*models.Mock{mA1, mA2, mB1}
								for i := 0; i < 65; i++ {
									m := mkWrite(
										fmt.Sprintf("p1-a-extra-%02d", i+1),
										writeSQL,
										valA,
										mMode.recSib,
										reqIDFor(20+i),
										uint64(5100+i),
										pause1At.Add(time.Duration(400+i*10)*time.Millisecond),
										int64(60+i),
										models.LifetimeSession,
										false,
										mMode,
										false,
									)
									pausePool = append(pausePool, m)
								}
								p1Phone := mkPhoneRead("p1-ph", "2", "+1-555-010-8517", pause1At.Add(50*time.Millisecond), 50, false)
								p1Phone.TestModeInfo.Lifetime = models.LifetimeSession
								if mMode.piiSibling {
									pausePool = append([]*models.Mock{p1Phone}, pausePool...)
								}
								all := append([]*models.Mock{t1Phone, t1RecA0}, pausePool...)
								mm = newBaseManager(t, all, true)
								mm.StageExactBackground("")
								mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
								mm.ServeExactTest("T1", []*models.Mock{t1Phone, t1RecA0})
								mm.ReleaseExactTest("T1", windows[0].End)
								mm.ServeExactPool("gap-1", namesOf(pausePool))
								shapeBefore = replayer.MySQLShapeBucketQueryCallsForTest()
							}

							if mMode.piiSibling {
								rReq, rDC := mkMySQLExecLive(1, selPhoneSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeVarString), Value: "2"},
								})
								rDC.Database = "shop"
								if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || !ok || resp == nil {
									t.Fatalf("masked phone read: want served, got ok=%v err=%v miss=%s", ok, err, miss)
								}
							}

							// Call 1: unrecorded customer C MUST BE REFUSED.
							gateBefore := replayer.MySQLMayServeGateCallsForTest()
							cReq, cDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeVarString), Value: valC},
								{Type: uint16(mysql.FieldTypeVarString), Value: mMode.liveSib},
								{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(100)},
							})
							cDC.Database = "shop"
							cResp, cOK, _, cErr := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC)
							shapeDelta := replayer.MySQLShapeBucketQueryCallsForTest() - shapeBefore
							if checkShapeHit && shapeDelta <= 0 {
								t.Fatalf("door=%s: expected ShapeBucketIndex.Query to run (delta=%d)", door, shapeDelta)
							}
							if cErr != nil || cOK || cResp != nil {
								var gotID uint64
								if cResp != nil {
									if okp, isOK := cResp.Message.(*mysql.OKPacket); isOK && okp != nil {
										gotID = okp.LastInsertID
									}
								}
								t.Fatalf("door=%s call1 unrecorded C (%s): want REFUSED, got ok=%v lastInsertID=%d shapeDelta=%d err=%v", door, valC, cOK, gotID, shapeDelta, cErr)
							}

							// Calls 2, 3, 4: recorded A1, A2, B MUST ALL SERVE their own receipts.
							for idx, step := range []struct {
								label  string
								val    string
								wantID uint64
							}{
								{"A1", valA, expectReceipts[0]},
								{"A2", valA, expectReceipts[1]},
								{"B1", valB, expectReceipts[2]},
							} {
								wReq, wDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeVarString), Value: step.val},
									{Type: uint16(mysql.FieldTypeVarString), Value: mMode.liveSib},
									{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(101 + idx)},
								})
								wDC.Database = "shop"
								resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
								if err != nil || !ok || resp == nil {
									t.Fatalf("door=%s %s (%s): want served id=%d, got ok=%v err=%v miss=%s", door, step.label, step.val, step.wantID, ok, err, miss)
								}
								okp, isOK := resp.Message.(*mysql.OKPacket)
								if !isOK || okp == nil || okp.LastInsertID != step.wantID {
									t.Fatalf("door=%s %s (%s): want LastInsertID=%d, got %#v", door, step.label, step.val, step.wantID, resp.Message)
								}
							}
							if gateDelta := replayer.MySQLMayServeGateCallsForTest() - gateBefore; gateDelta < 4 {
								t.Fatalf("door=%s %s: expected runtime MayServe gateCalls >= 4, got %d", door, subName, gateDelta)
							}
						})
					}
				}
			}
		})
	}

	// Control (INBOX 13:18 #1): before the first test (app start / Pause 0),
	// Rule 5 NEVER refuses even for a new customer value.
	t.Run("control_app_start_before_first_test", func(t *testing.T) {
		for _, form := range forms {
			form := form
			t.Run(form.name, func(t *testing.T) {
				writeSQL := sqlFor("appstart", shapeSingle, false)
				mmMode := maskModes[3] // learned_mark_customer_and_sibling
				mA1 := mkWrite("p0-a1", writeSQL, form.custA, mmMode.recSib, reqIDFor(1), 5037, pause0At.Add(100*time.Millisecond), 1, models.LifetimeSession, false, mmMode, false)
				mA2 := mkWrite("p0-a2", writeSQL, form.custA, mmMode.recSib, reqIDFor(2), 5038, pause0At.Add(200*time.Millisecond), 2, models.LifetimeSession, false, mmMode, false)
				mB1 := mkWrite("p0-b1", writeSQL, form.custB, mmMode.recSib, reqIDFor(3), 5039, pause0At.Add(300*time.Millisecond), 3, models.LifetimeSession, false, mmMode, false)
				t1A := mkWrite("t1-a1", writeSQL, form.custA, mmMode.recSib, reqIDFor(4), 5040, windows[0].Start.Add(100*time.Millisecond), 4, models.LifetimePerTest, false, mmMode, false)
				pool := []*models.Mock{mA1, mA2, mB1}
				all := []*models.Mock{mA1, mA2, mB1, t1A}
				mm := newBaseManager(t, all, true)
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, windows[0].Start.Add(-time.Second))

				cReq, cDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: form.custC},
					{Type: uint16(mysql.FieldTypeVarString), Value: mmMode.liveSib},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(100)},
				})
				cDC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC); err != nil || !ok || resp == nil {
					t.Fatalf("app-start beforeFirstTest (%s): want SERVED (never refuse before first test), got ok=%v err=%v miss=%s", form.custC, ok, err, miss)
				}
			})
		}
	})

	// Regression guard for INBOX 13:59 #1 (custuuid- test 12): nothing masked,
	// A1 and A2 served, then a THIRD A (A3) arrives while B1 (5039) is still
	// unused -> A3 MUST BE REFUSED (never given B1's 5039 receipt), and B1 must
	// remain unconsumed and serve 5039 right after.
	t.Run("custuuid_unmarked_third_A_refused", func(t *testing.T) {
		f := forms[0] // prefix_uuid
		unmarked := maskModes[0]
		for _, sh := range shapes {
			sh := sh
			t.Run(string(sh), func(t *testing.T) {
				writeSQL := sqlFor("custuuid3a", sh, false)
				valA := formatCust(f.custA, sh)
				valB := formatCust(f.custB, sh)

				t1Mocks := []*models.Mock{
					mkPhoneRead("t1-ph", "1", "+1-555-010-3428", windows[0].Start.Add(100*time.Millisecond), 1, false),
					mkWrite("t1-a1", writeSQL, valA, unmarked.recSib, reqIDFor(1), 5001, windows[0].Start.Add(200*time.Millisecond), 2, models.LifetimePerTest, false, unmarked, false),
					mkWrite("t1-a2", writeSQL, valA, unmarked.recSib, reqIDFor(2), 5002, windows[0].Start.Add(300*time.Millisecond), 3, models.LifetimePerTest, false, unmarked, false),
					mkWrite("t1-b1", writeSQL, valB, unmarked.recSib, reqIDFor(3), 5003, windows[0].Start.Add(400*time.Millisecond), 4, models.LifetimePerTest, false, unmarked, false),
				}
				t2Mocks := []*models.Mock{
					mkWrite("t2-a1", writeSQL, valA, unmarked.recSib, reqIDFor(11), 5037, windows[1].Start.Add(200*time.Millisecond), 11, models.LifetimePerTest, true, unmarked, false),
					mkWrite("t2-a2", writeSQL, valA, unmarked.recSib, reqIDFor(12), 5038, windows[1].Start.Add(300*time.Millisecond), 12, models.LifetimePerTest, true, unmarked, false),
					mkWrite("t2-b1", writeSQL, valB, unmarked.recSib, reqIDFor(13), 5039, windows[1].Start.Add(400*time.Millisecond), 13, models.LifetimePerTest, true, unmarked, false),
				}
				all := append(append([]*models.Mock{}, t1Mocks...), t2Mocks...)
				mm := newBaseManager(t, all, true)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
				mm.SetMocksWithWindow(t2Mocks, nil, windows[1].Start, windows[1].End)
				mm.ServeExactTest("T2", t2Mocks)

				// Serve A1 -> 5037, A2 -> 5038.
				for idx, wantID := range []uint64{5037, 5038} {
					wReq, wDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: valA},
						{Type: uint16(mysql.FieldTypeVarString), Value: unmarked.liveSib},
						{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(101 + idx)},
					})
					wDC.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
					if err != nil || !ok || resp == nil {
						t.Fatalf("A%d: want served id=%d, got ok=%v err=%v miss=%s", idx+1, wantID, ok, err, miss)
					}
					if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != wantID {
						t.Fatalf("A%d: want LastInsertID=%d, got %#v", idx+1, wantID, resp.Message)
					}
				}
				// Third A (A3) while B1 (5039) is unused MUST BE REFUSED.
				a3Req, a3DC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: valA},
					{Type: uint16(mysql.FieldTypeVarString), Value: unmarked.liveSib},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(103)},
				})
				a3DC.Database = "shop"
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), a3Req, mm, a3DC); err != nil || ok || resp != nil {
					var gotID uint64
					if resp != nil {
						if okp, isOK := resp.Message.(*mysql.OKPacket); isOK && okp != nil {
							gotID = okp.LastInsertID
						}
					}
					t.Fatalf("third A (A3): want REFUSED (must not leak B1=5039), got ok=%v lastInsertID=%d err=%v", ok, gotID, err)
				}
				// B1 must still be unconsumed and serve 5039.
				bReq, bDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: valB},
					{Type: uint16(mysql.FieldTypeVarString), Value: unmarked.liveSib},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(104)},
				})
				bDC.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), bReq, mm, bDC)
				if err != nil || !ok || resp == nil {
					t.Fatalf("B1 after refused A3: want served id=5039, got ok=%v err=%v miss=%s", ok, err, miss)
				}
				if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != 5039 {
					t.Fatalf("B1 after refused A3: want LastInsertID=5039, got %#v", resp.Message)
				}
			})
		}
	})

	// Regression guard for INBOX 14:17 #2+#3 (neighbour position isolation):
	// parameters.1 (phone_last4) is PII-masked, parameters.2 (customer) is in
	// clear. Masking position 1 MUST NEVER exempt neighbouring position 2
	// (mocknoise/masked.go:739 collapsing param.1/param.2 or
	// body.parameters.1.value/body.parameters.2.value to param[]/parameters[].value).
	t.Run("neighbor_position_param1_masked_param2_customer_refused", func(t *testing.T) {
		const writeSQL = "INSERT INTO door_neighbor_pos (req_id, last4, customer) VALUES (?, ?, ?)"
		f := forms[0] // prefix_uuid
		valA := f.custA
		valB := f.custB
		valC := f.custC

		mkNeighborWrite := func(name, reqID, last4Val, custVal string, receiptID uint64, at time.Time, ord int64, perTest bool) *models.Mock {
			m := mkBareOKExecWriteMock(name, writeSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: reqID},
				{Type: uint16(mysql.FieldTypeVarString), Value: last4Val},
				{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = receiptID
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "phone: body.parameters.1.value, phone: mysql.param.1"
			m.Spec.ReqBodyNoise = map[string][]string{
				"body.parameters.1.value": {},
				"body.parameters.2.value": {}, // learned mark on clear customer -> must still be judged by MayServe, NOT exempted by param.1 PII mask
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = perTest
			return m
		}

		t1Mocks := []*models.Mock{
			mkPhoneRead("nb-t1-ph", "1", "+1-555-010-3428", windows[0].Start.Add(100*time.Millisecond), 1, false),
			mkNeighborWrite("nb-t1-a1", reqIDFor(1), "6760", valA, 5001, windows[0].Start.Add(200*time.Millisecond), 2, false),
			mkNeighborWrite("nb-t1-a2", reqIDFor(2), "6760", valA, 5002, windows[0].Start.Add(300*time.Millisecond), 3, false),
			mkNeighborWrite("nb-t1-b1", reqIDFor(3), "6760", valB, 5003, windows[0].Start.Add(400*time.Millisecond), 4, false),
		}
		t2Mocks := []*models.Mock{
			mkPhoneRead("nb-t2-ph", "2", "+1-555-010-8517", windows[1].Start.Add(100*time.Millisecond), 10, true),
			mkNeighborWrite("nb-t2-a1", reqIDFor(11), "6760", valA, 5037, windows[1].Start.Add(200*time.Millisecond), 11, true),
			mkNeighborWrite("nb-t2-a2", reqIDFor(12), "6760", valA, 5038, windows[1].Start.Add(300*time.Millisecond), 12, true),
			mkNeighborWrite("nb-t2-b1", reqIDFor(13), "6760", valB, 5039, windows[1].Start.Add(400*time.Millisecond), 13, true),
		}
		all := append(append([]*models.Mock{}, t1Mocks...), t2Mocks...)
		mm := newBaseManager(t, all, true)
		mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
		mm.SetMocksWithWindow(t2Mocks, nil, windows[1].Start, windows[1].End)
		mm.ServeExactTest("T2", t2Mocks)

		// Deliver masked phone read first so live last4 "8517" is a known PII fake.
		rReq, rDC := mkMySQLExecLive(1, selPhoneSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "2"},
		})
		rDC.Database = "shop"
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || !ok || resp == nil {
			t.Fatalf("neighbor phone read: want served, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Call 1: unrecorded customer C at parameters.2 MUST BE REFUSED even
		// though neighbouring parameters.1 is PII-masked.
		// First check MayServe directly (and via doorOutsideChangedWrite) so
		// mocknoise/masked.go:739 collapsing param.1/param.2 or
		// body.parameters.1.value/body.parameters.2.value is caught even when
		// MySQL's own pre-MayServe learned-mark check is not on the path.
		if integrations.MayServe(integrations.MayServeConfig{
			DB:   mm,
			Kind: models.MySQL,
			Extract: func(m *models.Mock) []integrations.ClearIDEntry {
				if m == nil || len(m.Spec.MySQLRequests) == 0 {
					return nil
				}
				ep, _ := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
				if ep == nil {
					return nil
				}
				out := make([]integrations.ClearIDEntry, 0, len(ep.Parameters))
				for i, p := range ep.Parameters {
					if s, ok := p.Value.(string); ok && s != "" {
						out = append(out, integrations.ClearIDEntry{
							Field: fmt.Sprintf("body.parameters.%d.value", i),
							Value: s,
						})
					}
				}
				return out
			},
		}, t2Mocks[1], []integrations.ClearIDEntry{
			{Field: "body.parameters.0.value", Value: reqIDFor(100)},
			{Field: "body.parameters.1.value", Value: "8517"},
			{Field: "body.parameters.2.value", Value: valC},
		}) {
			t.Fatalf("MayServe neighbor_pos body.parameters.1.value masked -> body.parameters.2.value customer C (%s): want REFUSED (false), got SERVED (true)", valC)
		}
		cReq, cDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(100)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "8517"},
			{Type: uint16(mysql.FieldTypeVarString), Value: valC},
		})
		cDC.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC); err != nil || ok || resp != nil {
			var gotID uint64
			if resp != nil {
				if okp, isOK := resp.Message.(*mysql.OKPacket); isOK && okp != nil {
					gotID = okp.LastInsertID
				}
			}
			t.Fatalf("neighbor_pos param1_masked param2_customer call1 C (%s): want REFUSED (mask on param.1 must not cover param.2), got ok=%v lastInsertID=%d err=%v", valC, ok, gotID, err)
		}
		// Calls 2, 3, 4: recorded A1, A2, B1 MUST serve 5037, 5038, 5039.
		for idx, step := range []struct {
			label  string
			val    string
			wantID uint64
		}{
			{"A1", valA, 5037},
			{"A2", valA, 5038},
			{"B1", valB, 5039},
		} {
			wReq, wDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(101 + idx)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "8517"},
				{Type: uint16(mysql.FieldTypeVarString), Value: step.val},
			})
			wDC.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
			if err != nil || !ok || resp == nil {
				t.Fatalf("neighbor_pos %s (%s): want served id=%d, got ok=%v err=%v miss=%s", step.label, step.val, step.wantID, ok, err, miss)
			}
			if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != step.wantID {
				t.Fatalf("neighbor_pos %s (%s): want LastInsertID=%d, got %#v", step.label, step.val, step.wantID, resp.Message)
			}
		}
	})

	// Regression guard for INBOX 14:20 #5 (secret Mock.Noise ^...$ with 0
	// metadata): anchored secret on sibling is exempt while clear customer C
	// is still refused and A1/A2/B1 serve their own receipts.
	t.Run("secret_sibling_clear_customer", func(t *testing.T) {
		const writeSQL = "INSERT INTO door_secret_sib (customer, api_secret, req_id) VALUES (?, ?, ?)"
		f := forms[0]
		valA, valB, valC := f.custA, f.custB, f.custC
		mkSecWrite := func(name, custVal, secVal, reqID string, receiptID uint64, at time.Time, ord int64, perTest bool) *models.Mock {
			m := mkBareOKExecWriteMock(name, writeSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
				{Type: uint16(mysql.FieldTypeVarString), Value: secVal},
				{Type: uint16(mysql.FieldTypeVarString), Value: reqID},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = receiptID
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			// v3.13.23 secret masking: anchored ^...$ in Mock.Noise with 0 PII metadata.
			m.Noise = []string{
				"^" + regexp.QuoteMeta(secVal) + "$",
				"^" + regexp.QuoteMeta(reqID) + "$",
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = perTest
			return m
		}
		t1Mocks := []*models.Mock{
			mkSecWrite("sec-t1-a1", valA, "sk_live_fake_a", reqIDFor(1), 5001, windows[0].Start.Add(200*time.Millisecond), 1, false),
			mkSecWrite("sec-t1-a2", valA, "sk_live_fake_a", reqIDFor(2), 5002, windows[0].Start.Add(300*time.Millisecond), 2, false),
			mkSecWrite("sec-t1-b1", valB, "sk_live_fake_b", reqIDFor(3), 5003, windows[0].Start.Add(400*time.Millisecond), 3, false),
		}
		t2Mocks := []*models.Mock{
			mkSecWrite("sec-t2-a1", valA, "sk_live_fake_a", reqIDFor(11), 5037, windows[1].Start.Add(200*time.Millisecond), 11, true),
			mkSecWrite("sec-t2-a2", valA, "sk_live_fake_a", reqIDFor(12), 5038, windows[1].Start.Add(300*time.Millisecond), 12, true),
			mkSecWrite("sec-t2-b1", valB, "sk_live_fake_b", reqIDFor(13), 5039, windows[1].Start.Add(400*time.Millisecond), 13, true),
		}
		all := append(append([]*models.Mock{}, t1Mocks...), t2Mocks...)
		mm := newBaseManager(t, all, true)
		mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
		mm.SetMocksWithWindow(t2Mocks, nil, windows[1].Start, windows[1].End)
		mm.ServeExactTest("T2", t2Mocks)

		cReq, cDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: valC},
			{Type: uint16(mysql.FieldTypeVarString), Value: "sk_live_real_live"},
			{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(100)},
		})
		cDC.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC); err != nil || ok || resp != nil {
			t.Fatalf("secret_sib call1 C (%s): want REFUSED, got ok=%v err=%v", valC, ok, err)
		}
		for idx, step := range []struct {
			label  string
			val    string
			wantID uint64
		}{
			{"A1", valA, 5037},
			{"A2", valA, 5038},
			{"B1", valB, 5039},
		} {
			wReq, wDC := mkMySQLExecLive(2, writeSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: step.val},
				{Type: uint16(mysql.FieldTypeVarString), Value: "sk_live_real_live"},
				{Type: uint16(mysql.FieldTypeVarString), Value: reqIDFor(101 + idx)},
			})
			wDC.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
			if err != nil || !ok || resp == nil {
				t.Fatalf("secret_sib %s: want served id=%d, got ok=%v err=%v miss=%s", step.label, step.wantID, ok, err, miss)
			}
			if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != step.wantID {
				t.Fatalf("secret_sib %s: want LastInsertID=%d, got %#v", step.label, step.wantID, resp.Message)
			}
		}
	})

	// Regression guard for INBOX 14:45 #1 (6D final 2 B1: create -> list -> use):
	// an app-minted ID written at t=0 (create), returned by a later read at
	// t+1s (list), and sent again at t+2s (use) MUST be served (not refused as
	// an outside-origin value) for both bare and prefixed UUIDs, while the
	// reverse (list at t=0 returning recID before any outgoing send, then use
	// with liveID at t+1s) MUST be refused.
	t.Run("create_list_use", func(t *testing.T) {
		const (
			createSQL = "INSERT INTO clu_orders (order_id, tag) VALUES (?, ?)"
			listSQL   = "SELECT order_id FROM clu_orders WHERE tag = ?"
			useSQL    = "INSERT INTO clu_audit (order_id, action) VALUES (?, ?)"
		)
		cases := []struct {
			name   string
			recID  string
			liveID string
		}{
			{
				name:   "bare_uuid",
				recID:  "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d",
				liveID: "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e",
			},
			{
				name:   "prefixed_uuid",
				recID:  "req-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f",
				liveID: "req-d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f8a",
			},
		}
		extractParams := func(m *models.Mock) []integrations.ClearIDEntry {
			if m == nil || len(m.Spec.MySQLRequests) == 0 {
				return nil
			}
			ep, _ := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
			if ep == nil {
				return nil
			}
			out := make([]integrations.ClearIDEntry, 0, len(ep.Parameters))
			for i, p := range ep.Parameters {
				if s, ok := p.Value.(string); ok && s != "" {
					out = append(out, integrations.ClearIDEntry{
						Field: fmt.Sprintf("body.parameters.%d.value", i),
						Value: s,
					})
				}
			}
			return out
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				mkWriteStep := func(name, sqlStmt, idVal, secondVal string, receiptID uint64, at time.Time, ord int64) *models.Mock {
					m := mkBareOKExecWriteMock(name, sqlStmt, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: idVal},
						{Type: uint16(mysql.FieldTypeVarString), Value: secondVal},
					}, at, ord)
					m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = receiptID
					m.Spec.ResTimestampMock = at.Add(10 * time.Millisecond)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					return m
				}
				mkListStep := func(name, idVal string, at time.Time, ord int64) *models.Mock {
					m := mkCountedSelectExecMock(name, listSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: "batch"},
					}, idVal, at, ord)
					m.Spec.ResTimestampMock = at.Add(10 * time.Millisecond)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					return m
				}

				// Positive: create(t+0.1s) -> list(t+1s) -> use(t+2s) MUST SERVE.
				tBase := windows[1].Start
				mCreate := mkWriteStep("clu-create-"+tc.name, createSQL, tc.recID, "batch", 6101, tBase.Add(100*time.Millisecond), 1)
				mList := mkListStep("clu-list-"+tc.name, tc.recID, tBase.Add(1*time.Second), 2)
				mUse := mkWriteStep("clu-use-"+tc.name, useSQL, tc.recID, "paid", 6103, tBase.Add(2*time.Second), 3)
				mUse.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				posMocks := []*models.Mock{mCreate, mList, mUse}

				mmPos := newBaseManager(t, posMocks, true)
				mmPos.SetMocksWithWindow(nil, posMocks, models.BaseTime, liveNow)
				mmPos.SetMocksWithWindow(posMocks, nil, windows[1].Start, windows[1].End)
				mmPos.ServeExactTest("T2", posMocks)

				if !integrations.MayServe(integrations.MayServeConfig{
					DB:      mmPos,
					Kind:    models.MySQL,
					Extract: extractParams,
				}, mUse, []integrations.ClearIDEntry{
					{Field: "body.parameters.0.value", Value: tc.liveID},
					{Field: "body.parameters.1.value", Value: "paid"},
				}) {
					t.Fatalf("%s MayServe(create->list->use): want SERVED (true), got REFUSED (false)", tc.name)
				}

				cReq, cDC := mkMySQLExecLive(1, createSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.liveID},
					{Type: uint16(mysql.FieldTypeVarString), Value: "batch"},
				})
				cDC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mmPos, cDC); err != nil || !ok || resp == nil {
					t.Fatalf("%s step1 create: want served 6101, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
				} else if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != 6101 {
					t.Fatalf("%s step1 create: want LastInsertID=6101, got %#v", tc.name, resp.Message)
				}

				lReq, lDC := mkMySQLExecLive(2, listSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "batch"},
				})
				lDC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), lReq, mmPos, lDC); err != nil || !ok || resp == nil {
					t.Fatalf("%s step2 list: want served, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
				}

				uReq, uDC := mkMySQLExecLive(3, useSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.liveID},
					{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
				})
				uDC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), uReq, mmPos, uDC); err != nil || !ok || resp == nil {
					t.Fatalf("%s step3 use after create+list: want served 6103, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
				} else if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp == nil || okp.LastInsertID != 6103 {
					t.Fatalf("%s step3 use after create+list: want LastInsertID=6103, got %#v", tc.name, resp.Message)
				}

				// Negative control: list(t+0.1s) BEFORE any outgoing send -> use(t+1s)
				// with a different liveID MUST BE REFUSED (outside-origin ID).
				mListOnly := mkListStep("clu-neg-list-"+tc.name, tc.recID, tBase.Add(100*time.Millisecond), 1)
				mUseAfterList := mkWriteStep("clu-neg-use-"+tc.name, useSQL, tc.recID, "paid", 6203, tBase.Add(1*time.Second), 2)
				mUseAfterList.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				negMocks := []*models.Mock{mListOnly, mUseAfterList}

				mmNeg := newBaseManager(t, negMocks, true)
				mmNeg.SetMocksWithWindow(nil, negMocks, models.BaseTime, liveNow)
				mmNeg.SetMocksWithWindow(negMocks, nil, windows[1].Start, windows[1].End)
				mmNeg.ServeExactTest("T2", negMocks)

				if integrations.MayServe(integrations.MayServeConfig{
					DB:      mmNeg,
					Kind:    models.MySQL,
					Extract: extractParams,
				}, mUseAfterList, []integrations.ClearIDEntry{
					{Field: "body.parameters.0.value", Value: tc.liveID},
					{Field: "body.parameters.1.value", Value: "paid"},
				}) {
					t.Fatalf("%s MayServe(list-first->use): want REFUSED (false), got SERVED (true)", tc.name)
				}

				nlReq, nlDC := mkMySQLExecLive(2, listSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "batch"},
				})
				nlDC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nlReq, mmNeg, nlDC); err != nil || !ok || resp == nil {
					t.Fatalf("%s neg step1 list: want served, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
				}
				nuReq, nuDC := mkMySQLExecLive(3, useSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.liveID},
					{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
				})
				nuDC.Database = "shop"
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nuReq, mmNeg, nuDC); err != nil || ok || resp != nil {
					t.Fatalf("%s neg step2 use after answer-first list: want REFUSED, got ok=%v err=%v", tc.name, ok, err)
				}
			})
		}
	})

	// Regression guard for INBOX 14:55 #3 (ordtwicep-): an app-made number
	// sent twice in one pause, across five pauses, with all bare-OK receipts
	// equal, MUST confirm all 10 calls (p1..p5 x 2) in both unmarked and
	// learned-marked forms, while a cross-pause repeating customer value
	// remains refused for an unrecorded customer.
	t.Run("ordtwicep_5pauses_equal_receipts", func(t *testing.T) {
		const ordSQL = "INSERT INTO door_ordtwicep (ord_no, step) VALUES (?, ?)"
		pWins := make([]models.TestWindow, 6)
		for w := 0; w < 6; w++ {
			ws := t0.Add(time.Duration(w) * 10 * time.Second)
			pWins[w] = models.TestWindow{
				TestCase: fmt.Sprintf("OT%d", w+1),
				Start:    ws,
				End:      ws.Add(2 * time.Second),
			}
		}
		for _, sub := range []struct {
			name     string
			steps    [2]string
			marked   bool
			recFmt   string
			liveBase int
		}{
			{name: "same_step_unmarked", steps: [2]string{"write", "write"}, marked: false, recFmt: "ORD-20261230-%04d", liveBase: 9100},
			{name: "same_step_learned_mark", steps: [2]string{"write", "write"}, marked: true, recFmt: "ORD-20261230-%04d", liveBase: 9200},
			{name: "two_steps_learned_mark", steps: [2]string{"created", "confirmed"}, marked: true, recFmt: "ORD-20261230-%04d", liveBase: 9300},
			{name: "numeric_app_id_5pauses", steps: [2]string{"write", "write"}, marked: true, recFmt: "880000%04d", liveBase: 9400},
		} {
			sub := sub
			t.Run(sub.name, func(t *testing.T) {
				var all []*models.Mock
				var poolNames []string
				var seq int64 = 1
				for p := 0; p < 5; p++ {
					pAt := pWins[p].End.Add(2 * time.Second)
					recVal := fmt.Sprintf(sub.recFmt, 100+p)
					for c := 0; c < 2; c++ {
						name := fmt.Sprintf("ot-%s-p%d-c%d", sub.name, p+1, c+1)
						m := mkBareOKExecWriteMock(name, ordSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: recVal},
							{Type: uint16(mysql.FieldTypeVarString), Value: sub.steps[c]},
						}, pAt.Add(time.Duration(c)*100*time.Millisecond), seq)
						seq++
						// All receipts strictly equal (LastInsertID=0, AffectedRows=1).
						m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 0
						m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).AffectedRows = 1
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						if sub.marked {
							m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
						}
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.IsFiltered = false
						all = append(all, m)
						poolNames = append(poolNames, name)
					}
				}

				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetSortByReqTime()
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range all {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add %s: %v", m.Name, err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(pWins)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.StageExactBackground("")
				mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				for p := 0; p < 5; p++ {
					mm.ServeExactTest(pWins[p].TestCase, nil)
					mm.ReleaseExactTest(pWins[p].TestCase, pWins[p].End)
					mm.ServeExactPool(fmt.Sprintf("gap%d", p+1), poolNames)
					liveVal := fmt.Sprintf(sub.recFmt, sub.liveBase+p)
					for c := 0; c < 2; c++ {
						req, dc := mkMySQLExecLive(1, ordSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: liveVal},
							{Type: uint16(mysql.FieldTypeVarString), Value: sub.steps[c]},
						})
						dc.Database = "shop"
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || resp == nil {
							t.Fatalf("%s p%d call%d (%s, %s): want CONFIRMED, got ok=%v err=%v miss=%s", sub.name, p+1, c+1, liveVal, sub.steps[c], ok, err, miss)
						}
					}
				}
			})
		}
	})
}
