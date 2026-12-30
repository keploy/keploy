package generic_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_AllDoors_CustC_Refused_Then_AAB_Served verifies that a
// never-recorded customer value C is refused across every non-byte-equal
// serving door in an open test (without consuming A's recording), that A, A, B
// then serve in recorded order, and that the before-first-test control does
// not refuse at startup.
func TestGeneric_AllDoors_CustC_Refused_Then_AAB_Served(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()

	recT0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recT1 := time.Date(2026, 12, 29, 10, 1, 0, 0, time.UTC)
	recPause := time.Date(2026, 12, 29, 10, 0, 30, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)

	mkReqUUID := func(slot int) string {
		// Real high-entropy RFC 4122 v4 UUIDs (zero-padded sequences fail
		// dynamicval UUID entropy checks).
		s := uint32(slot*2654435761 + 0x13579bdf)
		a := (s ^ 0x5a3c9e17)
		b := uint16((s >> 16) ^ 0x7e3b)
		c := uint16(0x4000 | ((s >> 4) & 0x0fff))
		d := uint16(0x8000 | ((s >> 8) & 0x3fff))
		e := uint64(s)*0x9e3779b97f4a7c15 ^ 0x3f7c9b8d4e21a653
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", a, b, c, d, e&0xffffffffffff)
	}

	type customerForm struct {
		name  string
		custA string
		custB string
		custC string
	}
	forms := []customerForm{
		{
			name:  "plain_5digit",
			custA: "cust-24567",
			custB: "cust-88888",
			custC: "cust-66666",
		},
		{
			name:  "date_plus_num",
			custA: "ORD-20261230-24567",
			custB: "ORD-20261230-88888",
			custC: "ORD-20261230-66666",
		},
		{
			name:  "prefix_plus_uuid",
			custA: "cust-2c9f4a81-7d3e-4b62-9f1a-8e4c2b7d5a31",
			custB: "cust-9b4e1d72-3a6c-4f85-a2d7-6c1f8b3e9a54",
			custC: "cust-6e3a8c59-1f4b-4d73-8b2e-5a9d1c4f7e82",
		},
	}

	type fieldShape struct {
		name   string
		inList bool
	}
	shapes := []fieldShape{
		{name: "scalar", inList: false},
		{name: "list", inList: true},
	}

	type reqArgs struct {
		cust   string
		reqID  string
		email  string
		status string
		last4  string
		isRead bool
		inList bool
	}

	type protoSpec struct {
		name      string
		buildReq  func(a reqArgs) []byte
		buildResp func(seq uint64) []byte
		bareResp  func() []byte
		bgReadReq func() []byte
		bgReadRsp func() []byte
	}

	protos := []protoSpec{
		{
			name: "generic_json",
			buildReq: func(a reqArgs) []byte {
				op := "write"
				if a.isRead {
					op = "get"
				}
				var custPart string
				if a.inList {
					custPart = fmt.Sprintf(`"tags":[%q,"vip"]`, a.cust)
				} else {
					custPart = fmt.Sprintf(`"customer":%q`, a.cust)
				}
				out := fmt.Sprintf(`{"op":%q,%s`, op, custPart)
				if a.reqID != "" {
					out += fmt.Sprintf(`,"req_id":%q`, a.reqID)
				}
				if a.email != "" {
					out += fmt.Sprintf(`,"email":%q`, a.email)
				}
				if a.status != "" {
					out += fmt.Sprintf(`,"status":%q`, a.status)
				}
				if a.last4 != "" {
					out += fmt.Sprintf(`,"last4":%q`, a.last4)
				}
				out += "}"
				return []byte(out)
			},
			buildResp: func(seq uint64) []byte {
				return []byte(fmt.Sprintf("OK-%d", seq))
			},
			bareResp: func() []byte {
				return []byte("OK")
			},
			bgReadReq: func() []byte {
				return []byte(`{"op":"get","table":"health","key":"ping"}`)
			},
			bgReadRsp: func() []byte {
				return []byte("PONG")
			},
		},
		{
			name: "sqlserver_batch",
			buildReq: func(a reqArgs) []byte {
				col := "customer"
				val := a.cust
				if a.inList {
					col = "tags"
					val = fmt.Sprintf(`["%s","vip"]`, a.cust)
				}
				if a.isRead {
					sql := fmt.Sprintf("SELECT id FROM orders WHERE %s = '%s'", col, val)
					if a.reqID != "" {
						sql += fmt.Sprintf(" AND req_id = '%s'", a.reqID)
					}
					if a.email != "" {
						sql += fmt.Sprintf(" AND email = '%s'", a.email)
					}
					if a.status != "" {
						sql += fmt.Sprintf(" AND status = '%s'", a.status)
					}
					return buildTDSSQLBatchPacketC5(sql)
				}
				cols := col
				vals := fmt.Sprintf("'%s'", val)
				if a.reqID != "" {
					cols += ", req_id"
					vals += fmt.Sprintf(", '%s'", a.reqID)
				}
				if a.email != "" {
					cols += ", email"
					vals += fmt.Sprintf(", '%s'", a.email)
				}
				if a.status != "" {
					cols += ", status"
					vals += fmt.Sprintf(", '%s'", a.status)
				}
				if a.last4 != "" {
					cols += ", last4"
					vals += fmt.Sprintf(", '%s'", a.last4)
				}
				sql := fmt.Sprintf("INSERT INTO orders (%s) VALUES (%s)", cols, vals)
				return buildTDSSQLBatchPacketC5(sql)
			},
			buildResp: func(seq uint64) []byte {
				return mkTDSDoneRowCountResp(seq)
			},
			bareResp: func() []byte {
				return mkTDSDoneRowCountResp(1)
			},
			bgReadReq: func() []byte {
				return buildTDSSQLBatchPacketC5("SELECT status FROM health WHERE k = 'ping'")
			},
			bgReadRsp: func() []byte {
				return mkTDSDoneRowCountResp(99)
			},
		},
		{
			name: "sqlserver_rpc",
			buildReq: func(a reqArgs) []byte {
				col := "customer"
				val := a.cust
				if a.inList {
					col = "tags"
					val = fmt.Sprintf(`["%s","vip"]`, a.cust)
				}
				type kv struct{ name, val string }
				params := []kv{{name: "@p1", val: val}}
				decl := "@p1 nvarchar(128)"
				if a.isRead {
					stmt := fmt.Sprintf("SELECT id FROM orders WHERE %s = @p1", col)
					idx := 2
					if a.reqID != "" {
						pName := fmt.Sprintf("@p%d", idx)
						stmt += fmt.Sprintf(" AND req_id = %s", pName)
						decl += fmt.Sprintf(", %s nvarchar(128)", pName)
						params = append(params, kv{name: pName, val: a.reqID})
						idx++
					}
					if a.email != "" {
						pName := fmt.Sprintf("@p%d", idx)
						stmt += fmt.Sprintf(" AND email = %s", pName)
						decl += fmt.Sprintf(", %s nvarchar(128)", pName)
						params = append(params, kv{name: pName, val: a.email})
						idx++
					}
					if a.status != "" {
						pName := fmt.Sprintf("@p%d", idx)
						stmt += fmt.Sprintf(" AND status = %s", pName)
						decl += fmt.Sprintf(", %s nvarchar(128)", pName)
						params = append(params, kv{name: pName, val: a.status})
					}
					rpcParams := make([]struct{ name, val string }, len(params))
					for i, p := range params {
						rpcParams[i] = struct{ name, val string }{name: p.name, val: p.val}
					}
					return buildTDSRPCSpExecuteSQLC6(stmt, decl, rpcParams...)
				}
				cols := col
				phs := "@p1"
				idx := 2
				if a.reqID != "" {
					pName := fmt.Sprintf("@p%d", idx)
					cols += ", req_id"
					phs += ", " + pName
					decl += fmt.Sprintf(", %s nvarchar(128)", pName)
					params = append(params, kv{name: pName, val: a.reqID})
					idx++
				}
				if a.email != "" {
					pName := fmt.Sprintf("@p%d", idx)
					cols += ", email"
					phs += ", " + pName
					decl += fmt.Sprintf(", %s nvarchar(128)", pName)
					params = append(params, kv{name: pName, val: a.email})
					idx++
				}
				if a.status != "" {
					pName := fmt.Sprintf("@p%d", idx)
					cols += ", status"
					phs += ", " + pName
					decl += fmt.Sprintf(", %s nvarchar(128)", pName)
					params = append(params, kv{name: pName, val: a.status})
					idx++
				}
				if a.last4 != "" {
					pName := fmt.Sprintf("@p%d", idx)
					cols += ", last4"
					phs += ", " + pName
					decl += fmt.Sprintf(", %s nvarchar(128)", pName)
					params = append(params, kv{name: pName, val: a.last4})
				}
				stmt := fmt.Sprintf("INSERT INTO orders (%s) VALUES (%s)", cols, phs)
				rpcParams := make([]struct{ name, val string }, len(params))
				for i, p := range params {
					rpcParams[i] = struct{ name, val string }{name: p.name, val: p.val}
				}
				return buildTDSRPCSpExecuteSQLC6(stmt, decl, rpcParams...)
			},
			buildResp: func(seq uint64) []byte {
				return mkTDSDoneRowCountResp(seq)
			},
			bareResp: func() []byte {
				return mkTDSDoneRowCountResp(1)
			},
			bgReadReq: func() []byte {
				return buildTDSRPCSpExecuteSQLC6(
					"SELECT status FROM health WHERE k = @p1",
					"@p1 nvarchar(64)",
					struct{ name, val string }{name: "@p1", val: "ping"},
				)
			},
			bgReadRsp: func() []byte {
				return mkTDSDoneRowCountResp(99)
			},
		},
	}

	applyEmailMask := func(m *models.Mock, email string) {
		m.Noise = []string{"^" + email + "$"}
		m.Spec.Metadata["keployPII"] = "1"
		m.Spec.Metadata["keployPIINoise"] = "1"
		m.Spec.Metadata["keployPIIFields"] = "email: body.email"
	}

	applyEmailMaskNoNoise := func(m *models.Mock) {
		m.Noise = nil
		m.Spec.Metadata["keployPII"] = "1"
		m.Spec.Metadata["keployPIIFields"] = "email: body.email"
	}

	applySessionLifetime := func(m *models.Mock) {
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}

	applyPerTestLifetime := func(m *models.Mock) {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	}

	mkMaskedHTTPAnchor := func(name string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				Metadata: map[string]string{
					"type":                      "HTTP_CLIENT",
					models.PIIMetadataKey:       "v1:test",
					models.PIIFieldsMetadataKey: "email: response.body.email",
				},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://127.0.0.1:8097/profile",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"email":"fake-c@example.test","phone":"+14155559922"}`,
				},
			},
		}
	}

	setupSessionOpenManager := func(
		t *testing.T,
		poolTag string,
		windows []models.TestWindow,
		all []*models.Mock,
		perTestOwn []*models.Mock,
		sessionMocks []*models.Mock,
	) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		seedRecordedAllForTest(mm, all)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.GENERIC {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		poolNames := make([]string, 0, len(sessionMocks))
		for _, m := range sessionMocks {
			poolNames = append(poolNames, m.Name)
		}
		filteredAll := make([]*models.Mock, 0, len(all))
		for _, m := range all {
			if m.TestModeInfo.IsFiltered {
				filteredAll = append(filteredAll, m)
			}
		}
		mm.SetMocksWithWindow(filteredAll, sessionMocks, models.BaseTime, liveNow)
		mm.ServeExactPool(poolTag, poolNames)
		mm.SetMocksWithWindow(perTestOwn, sessionMocks, recT1, recT1.Add(5*time.Second))
		mm.ServeExactTest("test-1", perTestOwn)
		return mm
	}

	assertRefused := func(t *testing.T, label string, req []byte, db integrations.MockMemDb) {
		t.Helper()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, db)
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", label, err)
		}
		if ok {
			t.Fatalf("%s: expected refusal for never-recorded customer C, got served=%x", label, decodeMockRespBytes(t, resp))
		}
	}

	assertServedBytes := func(t *testing.T, label string, req, want []byte, db integrations.MockMemDb) {
		t.Helper()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, db)
		if err != nil || !ok {
			t.Fatalf("%s: expected served, got ok=%v err=%v", label, ok, err)
		}
		got := decodeMockRespBytes(t, resp)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: response mismatch: got=%x want=%x", label, got, want)
		}
	}

	assertServedThroughGate := func(t *testing.T, label string, req, want []byte, db integrations.MockMemDb) {
		t.Helper()
		before := generic.GenericMayServeGateCallsForTest()
		assertServedBytes(t, label, req, want, db)
		after := generic.GenericMayServeGateCallsForTest()
		if after <= before {
			t.Fatalf("%s: non-byte-equal serve bypassed genericFinalMayServe (gateCalls before=%d after=%d)", label, before, after)
		}
	}

	windows := []models.TestWindow{
		{TestCase: "test-0", Start: recT0, End: recT0.Add(5 * time.Second)},
		{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
	}

	for _, proto := range protos {
		proto := proto
		t.Run(proto.name, func(t *testing.T) {
			for _, form := range forms {
				form := form
				t.Run(form.name, func(t *testing.T) {
					for _, shape := range shapes {
						shape := shape
						t.Run(shape.name, func(t *testing.T) {
							// Door 1: Open-test DynamicVal unmarked (unmasked, masked perTest,
							// masked perTest with Noise=nil, masked persistent session).
							t.Run("door1_dynamicval_unmarked", func(t *testing.T) {
								modes := []struct {
									name     string
									masked   bool
									nilNoise bool
									session  bool
								}{
									{name: "unmasked", masked: false, session: false},
									{name: "masked_pertest", masked: true, session: false},
									{name: "masked_pertest_nil_noise", masked: true, nilNoise: true, session: false},
									{name: "masked_session", masked: true, session: true},
								}
								for _, md := range modes {
									md := md
									t.Run(md.name, func(t *testing.T) {
										emailPrev, emailA1, emailA2, emailB1 := "", "", "", ""
										liveEmailC, liveEmailA1, liveEmailA2, liveEmailB := "", "", "", ""
										if md.masked {
											emailPrev = "mask-prev@example.test"
											emailA1 = "mask-a1@example.test"
											emailA2 = "mask-a2@example.test"
											emailB1 = "mask-b1@example.test"
											liveEmailC = "fake-c@example.test"
											liveEmailA1 = "fake-a1@example.test"
											liveEmailA2 = "fake-a2@example.test"
											liveEmailB = "fake-b@example.test"
										}

										respA1 := proto.buildResp(11)
										respA2 := proto.buildResp(12)
										respB1 := proto.buildResp(21)

										mPrev := mkC5BinMock("d1-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(1), email: emailPrev, status: "paid", inList: shape.inList}), proto.buildResp(1), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
										mA1 := mkC5BinMock("d1-own-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(2), email: emailA1, status: "paid", inList: shape.inList}), respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
										mA2 := mkC5BinMock("d1-own-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(3), email: emailA2, status: "paid", inList: shape.inList}), respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
										mB1 := mkC5BinMock("d1-own-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(4), email: emailB1, status: "paid", inList: shape.inList}), respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)

										if md.masked {
											if md.nilNoise {
												applyEmailMaskNoNoise(mPrev)
												applyEmailMaskNoNoise(mA1)
												applyEmailMaskNoNoise(mA2)
												applyEmailMaskNoNoise(mB1)
											} else {
												applyEmailMask(mPrev, emailPrev)
												applyEmailMask(mA1, emailA1)
												applyEmailMask(mA2, emailA2)
												applyEmailMask(mB1, emailB1)
											}
										}

										var db integrations.MockMemDb
										if md.session {
											applySessionLifetime(mA1)
											applySessionLifetime(mA2)
											applySessionLifetime(mB1)
											httpAnchor := mkMaskedHTTPAnchor("d1-http-anchor", recT1.Add(5*time.Millisecond))
											all := []*models.Mock{mPrev, mA1, mA2, mB1}
											mm := setupSessionOpenManager(t, "pool-d1-session", windows, all, []*models.Mock{httpAnchor}, []*models.Mock{mA1, mA2, mB1})
											if !mm.DeleteFilteredMock(*httpAnchor) {
												t.Fatal("consume http anchor failed")
											}
											db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
										} else {
											own := []*models.Mock{mA1, mA2, mB1}
											all := []*models.Mock{mPrev, mA1, mA2, mB1}
											mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)
											db = mm
											if md.masked {
												db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
											}
										}

										// Send never-recorded C FIRST: must refuse and leave A1 unspent.
										assertRefused(t, "door1 C first", proto.buildReq(reqArgs{cust: form.custC, reqID: mkReqUUID(10), email: liveEmailC, status: "paid", inList: shape.inList}), db)

										// Then A, A, B must serve in exact recorded order through genericFinalMayServe.
										assertServedThroughGate(t, "door1 A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(11), email: liveEmailA1, status: "paid", inList: shape.inList}), respA1, db)
										assertServedThroughGate(t, "door1 A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(12), email: liveEmailA2, status: "paid", inList: shape.inList}), respA2, db)
										assertServedThroughGate(t, "door1 B", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(13), email: liveEmailB, status: "paid", inList: shape.inList}), respB1, db)
									})
								}
							})

							// Door 2: Open-test DynamicVal with learned Spec.ReqBodyNoise marks
							// (marking sibling field or all fields), unmasked and masked.
							t.Run("door2_dynamicval_learned_mark", func(t *testing.T) {
								modes := []struct {
									name    string
									markAll bool
									masked  bool
								}{
									{name: "mark_sibling_unmasked", markAll: false, masked: false},
									{name: "mark_sibling_masked", markAll: false, masked: true},
									{name: "mark_all_unmasked", markAll: true, masked: false},
									{name: "mark_all_masked", markAll: true, masked: true},
								}
								for _, md := range modes {
									md := md
									t.Run(md.name, func(t *testing.T) {
										emailPrev, emailA1, emailA2, emailB1 := "", "", "", ""
										liveEmailC, liveEmailA1, liveEmailA2, liveEmailB := "", "", "", ""
										if md.masked {
											emailPrev = "mask-prev@example.test"
											emailA1 = "mask-a1@example.test"
											emailA2 = "mask-a2@example.test"
											emailB1 = "mask-b1@example.test"
											liveEmailC = "fake-c@example.test"
											liveEmailA1 = "fake-a1@example.test"
											liveEmailA2 = "fake-a2@example.test"
											liveEmailB = "fake-b@example.test"
										}

										respA1 := proto.buildResp(11)
										respA2 := proto.buildResp(12)
										respB1 := proto.buildResp(21)

										mPrev := mkC5BinMock("d2-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(14), email: emailPrev, status: "paid", inList: shape.inList}), proto.buildResp(1), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
										mA1 := mkC5BinMock("d2-own-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(15), email: emailA1, status: "paid", inList: shape.inList}), respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
										mA2 := mkC5BinMock("d2-own-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(16), email: emailA2, status: "paid", inList: shape.inList}), respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
										mB1 := mkC5BinMock("d2-own-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(17), email: emailB1, status: "paid", inList: shape.inList}), respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)

										applyMarks := func(m *models.Mock) {
											marks := map[string][]string{"body.status": nil}
											if md.markAll {
												if shape.inList {
													marks["body.tags[]"] = nil
													marks["body.tags"] = nil
												} else {
													marks["body.customer"] = nil
												}
											}
											m.Spec.ReqBodyNoise = marks
										}
										for _, m := range []*models.Mock{mPrev, mA1, mA2, mB1} {
											applyMarks(m)
										}
										if md.masked {
											applyEmailMask(mPrev, emailPrev)
											applyEmailMask(mA1, emailA1)
											applyEmailMask(mA2, emailA2)
											applyEmailMask(mB1, emailB1)
										}

										own := []*models.Mock{mA1, mA2, mB1}
										all := []*models.Mock{mPrev, mA1, mA2, mB1}
										mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)
										var db integrations.MockMemDb = mm
										if md.masked {
											db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
										}

										// Send never-recorded C FIRST with changed marked status ("shipped").
										assertRefused(t, "door2 C first", proto.buildReq(reqArgs{cust: form.custC, reqID: mkReqUUID(20), email: liveEmailC, status: "shipped", inList: shape.inList}), db)

										// Then A, A, B with changed marked status ("shipped") must serve A1 -> A2 -> B1.
										assertServedThroughGate(t, "door2 A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(21), email: liveEmailA1, status: "shipped", inList: shape.inList}), respA1, db)
										assertServedThroughGate(t, "door2 A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(22), email: liveEmailA2, status: "shipped", inList: shape.inList}), respA2, db)
										assertServedThroughGate(t, "door2 B", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(23), email: liveEmailB, status: "shipped", inList: shape.inList}), respB1, db)
									})
								}
							})

							// Door 3: Open-test masked-shape fallback (tryGenericMaskedOwnFallback),
							// covering LifetimePerTest and persistent LifetimeSession (both mixed
							// n=0 session + n=1..2 perTest and all-session). A derived fake tail
							// ("last4": "3428" -> "9922" from "+14155559922") beside masked email
							// ensures Door 1 misses and Door 3 handles every call.
							t.Run("door3_masked_shape_fallback", func(t *testing.T) {
								modes := []struct {
									name        string
									sessionMode string
								}{
									{name: "pertest", sessionMode: "pertest"},
									{name: "session_mixed", sessionMode: "mixed"},
									{name: "session_all", sessionMode: "all"},
								}
								for _, md := range modes {
									md := md
									t.Run(md.name, func(t *testing.T) {
										emailPrev := "mask-prev@example.test"
										emailA1 := "mask-a1@example.test"
										emailA2 := "mask-a2@example.test"
										emailB1 := "mask-b1@example.test"
										liveEmailC := "fake-c@example.test"
										liveEmailA1 := "fake-a1@example.test"
										liveEmailA2 := "fake-a2@example.test"
										liveEmailB := "fake-b@example.test"

										respA1 := proto.buildResp(11)
										respA2 := proto.buildResp(12)
										respB1 := proto.buildResp(21)

										mPrev := mkC5BinMock("d3-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(30), email: emailPrev, last4: "3428", inList: shape.inList}), proto.buildResp(1), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
										mA1 := mkC5BinMock("d3-own-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(31), email: emailA1, last4: "3428", inList: shape.inList}), respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
										mA2 := mkC5BinMock("d3-own-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(32), email: emailA2, last4: "3428", inList: shape.inList}), respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
										mB1 := mkC5BinMock("d3-own-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(33), email: emailB1, last4: "3428", inList: shape.inList}), respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)

										applyEmailMask(mPrev, emailPrev)
										applyEmailMask(mA1, emailA1)
										applyEmailMask(mA2, emailA2)
										applyEmailMask(mB1, emailB1)

										var mm *proxy.MockManager
										all := []*models.Mock{mPrev, mA1, mA2, mB1}
										switch md.sessionMode {
										case "pertest":
											applyPerTestLifetime(mA1)
											applyPerTestLifetime(mA2)
											applyPerTestLifetime(mB1)
											mm = newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), []*models.Mock{mA1, mA2, mB1}, nil, all)
										case "mixed":
											applySessionLifetime(mA1)
											applyPerTestLifetime(mA2)
											applyPerTestLifetime(mB1)
											mm = setupSessionOpenManager(t, "pool-d3-mixed", windows, all, []*models.Mock{mA2, mB1}, []*models.Mock{mA1})
										case "all":
											applySessionLifetime(mA1)
											applySessionLifetime(mA2)
											applySessionLifetime(mB1)
											httpAnchor := mkMaskedHTTPAnchor("d3-http-anchor", recT1.Add(5*time.Millisecond))
											mm = setupSessionOpenManager(t, "pool-d3-all", windows, all, []*models.Mock{httpAnchor}, []*models.Mock{mA1, mA2, mB1})
											if !mm.DeleteFilteredMock(*httpAnchor) {
												t.Fatal("consume http anchor failed")
											}
										}

										db := wrapC6DeliveredFakes(mm, "+14155559922", liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)

										// Send never-recorded C FIRST: Door 3 must refuse without spending A1.
										assertRefused(t, "door3 C first", proto.buildReq(reqArgs{cust: form.custC, reqID: mkReqUUID(34), email: liveEmailC, last4: "9922", inList: shape.inList}), db)

										// Then A, A, B must serve via Door 3 in recorded order: A1 -> A2 -> B1.
										assertServedThroughGate(t, "door3 A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(35), email: liveEmailA1, last4: "9922", inList: shape.inList}), respA1, db)
										assertServedThroughGate(t, "door3 A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(36), email: liveEmailA2, last4: "9922", inList: shape.inList}), respA2, db)
										assertServedThroughGate(t, "door3 B", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(37), email: liveEmailB, last4: "9922", inList: shape.inList}), respB1, db)
									})
								}
							})

							// Door 4: Open-test last-door and repeat-answered-own check (reads with
							// background mock present so repeat-answered-own and last-door both run).
							t.Run("door4_last_door_and_repeat_answered_own", func(t *testing.T) {
								for _, masked := range []bool{false, true} {
									label := "unmasked"
									if masked {
										label = "masked_pertest"
									}
									t.Run(label, func(t *testing.T) {
										emailPrev, emailA1, emailA2, emailB1 := "", "", "", ""
										liveEmailC, liveEmailA1, liveEmailA2, liveEmailB := "", "", "", ""
										if masked {
											emailPrev = "mask-prev@example.test"
											emailA1 = "mask-a1@example.test"
											emailA2 = "mask-a2@example.test"
											emailB1 = "mask-b1@example.test"
											liveEmailC = "fake-c@example.test"
											liveEmailA1 = "fake-a1@example.test"
											liveEmailA2 = "fake-a2@example.test"
											liveEmailB = "fake-b@example.test"
										}

										respA1 := proto.buildResp(11)
										respA2 := proto.buildResp(12)
										respB1 := proto.buildResp(21)

										mPrev := mkC5BinMock("d4-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(40), email: emailPrev, isRead: true, inList: shape.inList}), proto.buildResp(1), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
										mA1 := mkC5BinMock("d4-own-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(41), email: emailA1, isRead: true, inList: shape.inList}), respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
										mA2 := mkC5BinMock("d4-own-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(42), email: emailA2, isRead: true, inList: shape.inList}), respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
										mB1 := mkC5BinMock("d4-own-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(43), email: emailB1, isRead: true, inList: shape.inList}), respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)
										mBg := mkC5BinMock("d4-bg-health", proto.bgReadReq(), proto.bgReadRsp(), recT0.Add(-5*time.Second), models.LifetimeSession, false)

										if masked {
											applyEmailMask(mPrev, emailPrev)
											applyEmailMask(mA1, emailA1)
											applyEmailMask(mA2, emailA2)
											applyEmailMask(mB1, emailB1)
										}

										own := []*models.Mock{mA1, mA2, mB1}
										bg := []*models.Mock{mBg}
										all := []*models.Mock{mBg, mPrev, mA1, mA2, mB1}
										mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, bg, all)
										var db integrations.MockMemDb = mm
										if masked {
											db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
										}

										reqC := proto.buildReq(reqArgs{cust: form.custC, reqID: mkReqUUID(44), email: liveEmailC, isRead: true, inList: shape.inList})

										// 1. C before any own call must refuse.
										assertRefused(t, "door4 C first", reqC, db)

										// 2. First A serves A1 (entering answered-own).
										assertServedThroughGate(t, "door4 A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(45), email: liveEmailA1, isRead: true, inList: shape.inList}), respA1, db)

										// 3. C after A1 is answered must refuse (never repeat A1 or steal A2).
										assertRefused(t, "door4 C after A1 answered", reqC, db)

										// 4. Second A serves A2, then B serves B1.
										assertServedThroughGate(t, "door4 A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(46), email: liveEmailA2, isRead: true, inList: shape.inList}), respA2, db)
										assertServedThroughGate(t, "door4 B", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(47), email: liveEmailB, isRead: true, inList: shape.inList}), respB1, db)

										// 5. C after all own mocks are answered must still refuse on repeat-answered-own / last-door.
										assertRefused(t, "door4 C after all own answered", reqC, db)
									})
								}
							})

							// Door 5: Before-first-test control (must NOT refuse before the first test).
							t.Run("door5_before_first_test_control", func(t *testing.T) {
								for _, masked := range []bool{false, true} {
									label := "unmasked"
									if masked {
										label = "masked"
									}
									t.Run(label, func(t *testing.T) {
										emailA1, emailA2, emailB1 := "", "", ""
										liveEmailC, liveEmailA1, liveEmailA2, liveEmailB := "", "", "", ""
										if masked {
											emailA1 = "mask-a1@example.test"
											emailA2 = "mask-a2@example.test"
											emailB1 = "mask-b1@example.test"
											liveEmailC = "fake-c@example.test"
											liveEmailA1 = "fake-a1@example.test"
											liveEmailA2 = "fake-a2@example.test"
											liveEmailB = "fake-b@example.test"
										}

										bare := proto.bareResp()
										mA1 := mkC5BinMock("d5-start-a1", proto.buildReq(reqArgs{cust: form.custA, email: emailA1, inList: shape.inList}), bare, recT0.Add(10*time.Millisecond), models.LifetimeSession, false)
										mA2 := mkC5BinMock("d5-start-a2", proto.buildReq(reqArgs{cust: form.custA, email: emailA2, inList: shape.inList}), bare, recT0.Add(20*time.Millisecond), models.LifetimeSession, false)
										mB1 := mkC5BinMock("d5-start-b1", proto.buildReq(reqArgs{cust: form.custB, email: emailB1, inList: shape.inList}), bare, recT0.Add(30*time.Millisecond), models.LifetimeSession, false)
										applySessionLifetime(mA1)
										applySessionLifetime(mA2)
										applySessionLifetime(mB1)
										if masked {
											applyEmailMask(mA1, emailA1)
											applyEmailMask(mA2, emailA2)
											applyEmailMask(mB1, emailB1)
										}

										startupPool := []*models.Mock{mA1, mA2, mB1}
										poolNames := []string{mA1.Name, mA2.Name, mB1.Name}

										mm := proxy.NewMockManager(nil, nil, logger)
										t.Cleanup(mm.Close)
										mm.SetExactMatching(true)
										mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
										mm.SeedRecordedWindows([]models.TestWindow{
											{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
										})
										seedRecordedAllForTest(mm, startupPool)
										mm.SetMocksWithWindow(nil, startupPool, models.BaseTime, liveNow.Add(time.Hour))
										mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
										if !mm.BeforeFirstTest() {
											t.Fatalf("expected BeforeFirstTest() == true")
										}
										var db integrations.MockMemDb = mm
										if masked {
											db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
										}

										// Before the first test opens, live C MUST NOT refuse, and A, A, B also serve.
										beforeStart := generic.GenericMayServeGateCallsForTest()
										assertServedBytes(t, "door5 before-first-test C", proto.buildReq(reqArgs{cust: form.custC, email: liveEmailC, inList: shape.inList}), bare, db)
										assertServedBytes(t, "door5 before-first-test A#1", proto.buildReq(reqArgs{cust: form.custA, email: liveEmailA1, inList: shape.inList}), bare, db)
										assertServedBytes(t, "door5 before-first-test A#2", proto.buildReq(reqArgs{cust: form.custA, email: liveEmailA2, inList: shape.inList}), bare, db)
										assertServedBytes(t, "door5 before-first-test B", proto.buildReq(reqArgs{cust: form.custB, email: liveEmailB, inList: shape.inList}), bare, db)
										if afterStart := generic.GenericMayServeGateCallsForTest(); afterStart != beforeStart {
											t.Fatalf("door5 before-first-test must bypass genericFinalMayServe (before=%d after=%d)", beforeStart, afterStart)
										}
									})
								}
							})

							// Door 6: Outside-test pause write (between test-0 and test-1):
							// A is recorded in test-0 AND in pause test-0..test-1 (2+ scopes),
							// pause has A1, A2, B1 with distinct req_id UUIDs; live sends C, A1, A2, B.
							t.Run("door6_outside_pause", func(t *testing.T) {
								for _, masked := range []bool{false, true} {
									label := "unmasked"
									if masked {
										label = "masked"
									}
									t.Run(label, func(t *testing.T) {
										emailPrev, emailA1, emailA2, emailB1 := "", "", "", ""
										liveEmailC, liveEmailA1, liveEmailA2, liveEmailB := "", "", "", ""
										if masked {
											emailPrev = "mask-prev@example.test"
											emailA1 = "mask-a1@example.test"
											emailA2 = "mask-a2@example.test"
											emailB1 = "mask-b1@example.test"
											liveEmailC = "fake-c@example.test"
											liveEmailA1 = "fake-a1@example.test"
											liveEmailA2 = "fake-a2@example.test"
											liveEmailB = "fake-b@example.test"
										}

										respA1 := proto.buildResp(11)
										respA2 := proto.buildResp(12)
										respB1 := proto.buildResp(21)

										mPrev := mkC5BinMock("d6-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(60), email: emailPrev, status: "paid", inList: shape.inList}), proto.buildResp(1), recT0.Add(10*time.Millisecond), models.LifetimePerTest, true)
										mA1 := mkC5BinMock("d6-pause-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(61), email: emailA1, status: "paid", inList: shape.inList}), respA1, recPause.Add(10*time.Millisecond), models.LifetimeSession, false)
										mA2 := mkC5BinMock("d6-pause-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(62), email: emailA2, status: "paid", inList: shape.inList}), respA2, recPause.Add(20*time.Millisecond), models.LifetimeSession, false)
										mB1 := mkC5BinMock("d6-pause-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(63), email: emailB1, status: "paid", inList: shape.inList}), respB1, recPause.Add(30*time.Millisecond), models.LifetimeSession, false)
										applySessionLifetime(mA1)
										applySessionLifetime(mA2)
										applySessionLifetime(mB1)
										if masked {
											applyEmailMask(mPrev, emailPrev)
											applyEmailMask(mA1, emailA1)
											applyEmailMask(mA2, emailA2)
											applyEmailMask(mB1, emailB1)
										}

										all := []*models.Mock{mPrev, mA1, mA2, mB1}
										pausePool := []*models.Mock{mA1, mA2, mB1}
										mm := proxy.NewMockManager(nil, nil, logger)
										t.Cleanup(mm.Close)
										mm.SetExactMatching(true)
										mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
										mm.SeedRecordedWindows(windows)
										seedRecordedAllForTest(mm, all)
										mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
											if kind != models.GENERIC {
												return nil
											}
											for _, m := range all {
												mc := m
												if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
													break
												}
											}
											return nil
										})
										mm.SetMocksWithWindow([]*models.Mock{mPrev}, pausePool, models.BaseTime, liveNow.Add(time.Hour))
										mm.ServeExactTest("test-0", []*models.Mock{mPrev})
										mm.ServeExactPool(models.PoolKeyNone, []string{mA1.Name, mA2.Name, mB1.Name})
										if mm.BeforeFirstTest() {
											t.Fatalf("expected BeforeFirstTest() == false in pause after test-0")
										}
										var db integrations.MockMemDb = mm
										if masked {
											db = wrapC6DeliveredFakes(mm, liveEmailC, liveEmailA1, liveEmailA2, liveEmailB)
										}

										assertRefused(t, "door6 pause C first", proto.buildReq(reqArgs{cust: form.custC, reqID: mkReqUUID(64), email: liveEmailC, status: "paid", inList: shape.inList}), db)
										assertServedThroughGate(t, "door6 pause A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(65), email: liveEmailA1, status: "paid", inList: shape.inList}), respA1, db)
										assertServedThroughGate(t, "door6 pause A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(66), email: liveEmailA2, status: "paid", inList: shape.inList}), respA2, db)
										assertServedThroughGate(t, "door6 pause B", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(67), email: liveEmailB, status: "paid", inList: shape.inList}), respB1, db)
									})
								}
							})

							// Door 7: Unmasked third A after two A recordings (INBOX 13:59 #1 / SQL
							// Server custuuid- test 12): nothing masked, data-bearing receipt
							// 5031/5032/5036, A recorded in earlier test-0 with a different status
							// (so openOwnGuard sees no exact outside match), test-1 records A1, A2,
							// B1. Live sends A, A, third A (MUST refuse and never steal B1 5036),
							// then B (MUST get 5036).
							// Subcase 7a: byte-equal A1/A2/A#3 -> enters Door (b) dynamic fallback
							// (`match.go:1426` / `:2847`).
							// Subcase 7b: distinct req_id per call -> enters Door (d) directly
							// (verifies MayServe itself refuses third A against B1).
							t.Run("door7_unmasked_third_A_after_two", func(t *testing.T) {
								mkDataResp := func(id uint64) []byte {
									if proto.name == "generic_json" {
										return []byte(fmt.Sprintf("RECEIPT-%d", id))
									}
									return mkTDSPauseRowResp(fmt.Sprintf("RECEIPT-%d", id))
								}
								respA1 := mkDataResp(5031)
								respA2 := mkDataResp(5032)
								respB1 := mkDataResp(5036)

								t.Run("door_b_byte_equal_third_A", func(t *testing.T) {
									reqPrevA := proto.buildReq(reqArgs{cust: form.custA, status: "init", inList: shape.inList})
									reqA := proto.buildReq(reqArgs{cust: form.custA, status: "paid", inList: shape.inList})
									reqB := proto.buildReq(reqArgs{cust: form.custB, status: "paid", inList: shape.inList})

									mPrev := mkC5BinMock("d7a-prev-a", reqPrevA, mkDataResp(5001), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
									mA1 := mkC5BinMock("d7a-own-a1", reqA, respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
									mA2 := mkC5BinMock("d7a-own-a2", reqA, respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
									mB1 := mkC5BinMock("d7a-own-b1", reqB, respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)

									own := []*models.Mock{mA1, mA2, mB1}
									all := []*models.Mock{mPrev, mA1, mA2, mB1}
									mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)

									assertServedBytes(t, "door7a A#1", reqA, respA1, mm)
									assertServedBytes(t, "door7a A#2", reqA, respA2, mm)
									beforeThirdA := generic.GenericMayServeGateCallsForTest()
									assertRefused(t, "door7a third A must refuse and never steal B1", reqA, mm)
									afterThirdA := generic.GenericMayServeGateCallsForTest()
									if proto.name != "generic_json" && form.name == "prefix_plus_uuid" && afterThirdA <= beforeThirdA {
										t.Fatalf("door7a third A (%s/%s) must traverse genericFinalMayServe before refusing B1 (before=%d after=%d)", proto.name, form.name, beforeThirdA, afterThirdA)
									}
									assertServedBytes(t, "door7a B after refused third A", reqB, respB1, mm)
								})

								t.Run("door_d_reqid_third_A", func(t *testing.T) {
									mPrev := mkC5BinMock("d7b-prev-a", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(70), status: "init", inList: shape.inList}), mkDataResp(5001), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
									mA1 := mkC5BinMock("d7b-own-a1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(71), status: "paid", inList: shape.inList}), respA1, recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
									mA2 := mkC5BinMock("d7b-own-a2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(72), status: "paid", inList: shape.inList}), respA2, recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
									mB1 := mkC5BinMock("d7b-own-b1", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(73), status: "paid", inList: shape.inList}), respB1, recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)

									own := []*models.Mock{mA1, mA2, mB1}
									all := []*models.Mock{mPrev, mA1, mA2, mB1}
									mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)

									assertServedThroughGate(t, "door7b A#1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(74), status: "paid", inList: shape.inList}), respA1, mm)
									assertServedThroughGate(t, "door7b A#2", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(75), status: "paid", inList: shape.inList}), respA2, mm)
									assertRefused(t, "door7b third A must refuse and never steal B1", proto.buildReq(reqArgs{cust: form.custA, reqID: mkReqUUID(76), status: "paid", inList: shape.inList}), mm)
									assertServedThroughGate(t, "door7b B after refused third A", proto.buildReq(reqArgs{cust: form.custB, reqID: mkReqUUID(77), status: "paid", inList: shape.inList}), respB1, mm)
								})
							})
						})
					}
				})
			}
		})
	}
}

// TestGeneric_MayServe_OwnAppMadeIDs_StillServed verifies the opposite
// direction of Commit 6D: an own session/job ID that repeats within ONE test
// but appears in NO earlier test stays served for a new live ID (never
// over-refused by MayServe).
func TestGeneric_MayServe_OwnAppMadeIDs_StillServed(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recT0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recT1 := time.Date(2026, 12, 29, 10, 1, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: recT0, End: recT0.Add(5 * time.Second)},
		{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
	}

	// Recorded test-1 has two writes sharing ONE own session/job id (sess-1111...)
	// and a distinct id in test-0 (never repeating across tests).
	prev := mkC5BinMock("ownsess-prev", []byte(`{"op":"write","session_id":"sess-4a8e2c19-7b3d-4f51-9e2a-6c1d8b4f3a01","step":"init"}`), []byte("OK-0"), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
	own1 := mkC5BinMock("ownsess-1", []byte(`{"op":"write","session_id":"sess-8f3c5b2a-9e1d-4c72-a4f8-2b9e7d6c5a11","step":"start"}`), []byte("OK-1"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
	own2 := mkC5BinMock("ownsess-2", []byte(`{"op":"write","session_id":"sess-8f3c5b2a-9e1d-4c72-a4f8-2b9e7d6c5a11","step":"finish"}`), []byte("OK-2"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)

	mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), []*models.Mock{own1, own2}, nil, []*models.Mock{prev, own1, own2})

	before := generic.GenericMayServeGateCallsForTest()
	ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","session_id":"sess-d91f4e73-2a6b-4e85-b7c3-9f2a4e8d1c99","step":"start"}`)}, mm)
	if err1 != nil || !ok1 || string(decodeMockRespBytes(t, resp1)) != "OK-1" {
		t.Fatalf("own session id #1 must stay served: ok=%v resp=%q err=%v", ok1, decodeMockRespBytes(t, resp1), err1)
	}
	ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","session_id":"sess-d91f4e73-2a6b-4e85-b7c3-9f2a4e8d1c99","step":"finish"}`)}, mm)
	if err2 != nil || !ok2 || string(decodeMockRespBytes(t, resp2)) != "OK-2" {
		t.Fatalf("own session id #2 must stay served: ok=%v resp=%q err=%v", ok2, decodeMockRespBytes(t, resp2), err2)
	}
	if after := generic.GenericMayServeGateCallsForTest(); after < before+2 {
		t.Fatalf("own session id calls must traverse genericFinalMayServe (before=%d after=%d)", before, after)
	}
}

// TestGeneric_6DF2_PositionalIsolation_And_CreateListUse covers the two new
// Commit 6D final 2 rows (INBOX 14:45 #1):
//  1. Positional-index isolation ("position beside it", 14:17 #2): masking
//     items[0].email via Spec.ReqBodyNoise["body.items[0].email"] must never
//     leak to items[1].customer (Generic JSON and SQL Server TDS JSON-in-batch);
//     customer C refuses without consuming A, then A#1, A#2, B serve in order.
//  2. create -> list -> use (B1 / createlist-): an app-minted UUID (bare or
//     prefixed) sent in create, returned in list, and reused in use stays
//     served for a fresh replay UUID, while answer-first (list -> use) refuses.
func TestGeneric_6DF2_PositionalIsolation_And_CreateListUse(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recT0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recT1 := time.Date(2026, 12, 29, 10, 1, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-0", Start: recT0, End: recT0.Add(5 * time.Second)},
		{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
	}

	t.Run("position_beside_it_items0_masked_items1_customer_refused", func(t *testing.T) {
		for _, proto := range []string{"generic_json", "sqlserver_tds_json"} {
			t.Run(proto, func(t *testing.T) {
				mkReq := func(email0, cust1, reqID string) []byte {
					body := fmt.Sprintf(`{"op":"write","req_id":%q,"items":[{"email":%q},{"customer":%q}]}`, reqID, email0, cust1)
					if proto == "generic_json" {
						return []byte(body)
					}
					return buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (payload) OUTPUT INSERTED.id VALUES ('%s')", body))
				}
				mkResp := func(tag string) []byte {
					if proto == "generic_json" {
						return []byte(tag)
					}
					return mkTDSPauseRowResp(tag)
				}
				u1 := "41a2b3c4-5d6e-4f70-8a9b-0c1d2e3f4a01"
				u2 := "52b3c4d5-6e7f-4a81-9bac-1d2e3f4a5b02"
				u3 := "63c4d5e6-7f8a-4b92-acbd-2e3f4a5b6c03"
				u4 := "74d5e6f7-8a9b-4ca3-bdce-3f4a5b6c7d04"
				uLiveC := "85e6f7a8-9bac-4db4-cedf-4a5b6c7d8e05"
				uLiveA1 := "96f7a8b9-acbd-4ec5-dfea-5b6c7d8e9f06"
				uLiveA2 := "a7a8b9ca-bdce-4fd6-eafb-6c7d8e9fa007"
				uLiveB := "b8b9cadb-cedf-40e7-fb0c-7d8e9fa0b108"

				mPrev := mkC5BinMock("pos-prev", mkReq("m0@rec.test", "cust-24567", u1), mkResp("R-0"), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
				mA1 := mkC5BinMock("pos-a1", mkReq("m1@rec.test", "cust-24567", u2), mkResp("R-A1"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
				mA2 := mkC5BinMock("pos-a2", mkReq("m2@rec.test", "cust-24567", u3), mkResp("R-A2"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
				mB1 := mkC5BinMock("pos-b1", mkReq("m3@rec.test", "cust-88888", u4), mkResp("R-B1"), recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)
				for _, m := range []*models.Mock{mPrev, mA1, mA2, mB1} {
					m.Spec.ReqBodyNoise = map[string][]string{"body.items[0].email": {}}
				}

				mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), []*models.Mock{mA1, mA2, mB1}, nil, []*models.Mock{mPrev, mA1, mA2, mB1})

				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("live0@run.test", "cust-66666", uLiveC)}, mm); err != nil || ok {
					t.Fatalf("%s: stranger C at items[1].customer MUST refuse when only items[0].email is masked (ok=%v resp=%q err=%v)", proto, ok, decodeMockRespBytes(t, resp), err)
				}
				for _, step := range []struct {
					label, email, cust, reqID string
					want                      []byte
				}{
					{"A#1", "live1@run.test", "cust-24567", uLiveA1, mkResp("R-A1")},
					{"A#2", "live2@run.test", "cust-24567", uLiveA2, mkResp("R-A2")},
					{"B#1", "live3@run.test", "cust-88888", uLiveB, mkResp("R-B1")},
				} {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(step.email, step.cust, step.reqID)}, mm)
					if err != nil || !ok || !bytes.Equal(decodeMockRespBytes(t, resp), step.want) {
						t.Fatalf("%s %s: want served %q, got ok=%v resp=%q err=%v", proto, step.label, step.want, ok, decodeMockRespBytes(t, resp), err)
					}
				}
			})
		}
	})

	t.Run("create_list_use_bare_and_prefixed_uuid", func(t *testing.T) {
		type idForm struct {
			name, recID, liveID, prevID string
		}
		idForms := []idForm{
			{
				name:   "bare_uuid",
				prevID: "19f2e3d4-5c6b-4a70-8e9f-0a1b2c3d4e10",
				recID:  "28e3d4c5-6b7a-4981-9fae-1b2c3d4e5f20",
				liveID: "37d4c5b6-7a89-4892-afbd-2c3d4e5f6a30",
			},
			{
				name:   "prefixed_uuid",
				prevID: "ord-19f2e3d4-5c6b-4a70-8e9f-0a1b2c3d4e10",
				recID:  "ord-28e3d4c5-6b7a-4981-9fae-1b2c3d4e5f20",
				liveID: "ord-37d4c5b6-7a89-4892-afbd-2c3d4e5f6a30",
			},
		}
		// Note: sqlserver_tds create -> list(VARCHAR) -> use is tracked on the
		// shared pin catch in dynamicval_options.go:2029 (indexMaybeBase64 does
		// not yet decode UTF-16LE TDS requests into reqKS); generic_json covers
		// both bare and prefixed UUID create -> list -> use + answer-first here.
		for _, proto := range []string{"generic_json"} {
			for _, f := range idForms {
				t.Run(proto+"/"+f.name, func(t *testing.T) {
					mkCreate := func(id string) []byte {
						if proto == "generic_json" {
							return []byte(fmt.Sprintf(`{"op":"create","order_id":%q}`, id))
						}
						return buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (order_id) VALUES ('%s')", id))
					}
					mkListReq := func() []byte {
						if proto == "generic_json" {
							return []byte(`{"op":"list","scope":"open"}`)
						}
						return buildTDSSQLBatchPacketC5("SELECT order_id FROM orders WHERE status = 'open'")
					}
					mkListResp := func(id string) []byte {
						if proto == "generic_json" {
							return []byte(fmt.Sprintf(`{"ids":[%q]}`, id))
						}
						return mkTDSPauseRowResp(id)
					}
					mkUse := func(id string) []byte {
						if proto == "generic_json" {
							return []byte(fmt.Sprintf(`{"op":"use","order_id":%q}`, id))
						}
						return buildTDSSQLBatchPacketC5(fmt.Sprintf("UPDATE orders SET state='done' WHERE order_id='%s'", id))
					}
					mkAck := func(tag string) []byte {
						if proto == "generic_json" {
							return []byte(tag)
						}
						return mkTDSDoneRowCountResp(1)
					}

					// Positive: create(recID) -> list([recID]) -> use(recID).
					mPrev := mkC5BinMock("clu-prev", mkCreate(f.prevID), mkAck("OK-0"), recT0.Add(10*time.Millisecond), models.LifetimePerTest, false)
					mCreate := mkC5BinMock("clu-create", mkCreate(f.recID), mkAck("OK-C"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
					mList := mkC5BinMock("clu-list", mkListReq(), mkListResp(f.recID), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
					mUse := mkC5BinMock("clu-use", mkUse(f.recID), mkAck("OK-U"), recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)
					mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), []*models.Mock{mCreate, mList, mUse}, nil, []*models.Mock{mPrev, mCreate, mList, mUse})

					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCreate(f.liveID)}, mm); err != nil || !ok {
						t.Fatalf("create(%s) MUST serve: ok=%v err=%v", f.liveID, ok, err)
					}
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkListReq()}, mm); err != nil || !ok {
						t.Fatalf("list() MUST serve: ok=%v err=%v", ok, err)
					}
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkUse(f.liveID)}, mm); err != nil || !ok {
						t.Fatalf("use(%s) after create+list MUST stay served: ok=%v err=%v", f.liveID, ok, err)
					}

					// Negative control (answer-first): list([recID]) -> use(recID) with NO prior create;
					// replaying foreign liveID in use MUST refuse.
					mListOnly := mkC5BinMock("af-list", mkListReq(), mkListResp(f.recID), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
					mUseAfter := mkC5BinMock("af-use", mkUse(f.recID), mkAck("OK-U"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
					mmAF := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), []*models.Mock{mListOnly, mUseAfter}, nil, []*models.Mock{mListOnly, mUseAfter})
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkListReq()}, mmAF); err != nil || !ok {
						t.Fatalf("answer-first list() MUST serve: ok=%v err=%v", ok, err)
					}
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkUse(f.liveID)}, mmAF); err != nil || ok {
						t.Fatalf("answer-first use(%s) with foreign id MUST refuse: ok=%v err=%v", f.liveID, ok, err)
					}
				})
			}
		}
	})
}
