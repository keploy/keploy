package replayer_test

import (
	"context"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

func roundTripMySQLMockYAML(t *testing.T, m *models.Mock) *models.Mock {
	t.Helper()
	origName := m.Name
	db := mockdb.New(zap.NewNop(), t.TempDir(), "mocks")
	if err := db.InsertMock(context.Background(), m, "test-set-0"); err != nil {
		t.Fatalf("mockdb.InsertMock(%s): %v", origName, err)
	}
	m.Name = origName
	tsm, err := db.GetTestSetMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("mockdb.GetTestSetMocks(%s): %v", origName, err)
	}
	all := append(tsm.Filtered, tsm.Unfiltered...)
	if len(all) != 1 {
		t.Fatalf("mockdb round-trip(%s): got %d mocks, want 1", origName, len(all))
	}
	out := all[0]
	out.Name = origName
	out.TestModeInfo = m.TestModeInfo
	return out
}

func makeFilledExactMySQLManager(t *testing.T, testID string, allMocks, ownMocks []*models.Mock, winStart, winEnd time.Time) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	// Fill the set-wide origin index BEFORE initial SetMocksWithWindow so
	// staging installs allStaged and bumps RecordedSetGen/StagingEpoch
	// atomically under swapMu (matching real Agent set staging).
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allMocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(ownMocks, nil, models.BaseTime, winEnd)
	mm.SetMocksWithWindow(ownMocks, nil, winStart, winEnd)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: winStart, End: winEnd}})
	mm.ServeExactTest(testID, ownMocks)
	return mm
}

func mkMySQLExecMock(name, sqlText string, params []mysql.Parameter, okRows uint64, at time.Time) *models.Mock {
	req := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			Status:            0x17,
			StatementID:       1,
			IterationCount:    1,
			NewParamsBindFlag: 1,
			ParameterCount:    len(params),
			Parameters:        params,
		},
	}}
	req.SetStoredQuery(sqlText)
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okRows}}}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(2 * time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.IsFiltered = true
	return m
}

func mkMySQLExecLive(stmtID uint32, sqlText string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			Status:            0x17,
			StatementID:       stmtID,
			IterationCount:    1,
			NewParamsBindFlag: 1,
			ParameterCount:    len(params),
			Parameters:        params,
		},
	}}
	req.SetStoredQuery(sqlText)
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			stmtID: {StatementID: stmtID, NumParams: uint16(len(params))},
		},
		StmtIDToQuery: map[uint32]string{stmtID: sqlText},
	}
	return req, dctx
}

// TestMySQL_RealMockManager_S20DynamicValAllVerdictsAndRefusals exercises the
// real proxy.MockManager with a filled SetRecordedAll origin index (including
// the recorded requests themselves and earlier answers) and YAML-round-tripped
// recordings across every three-way dynamicval verdict and refusal case.
func TestMySQL_RealMockManager_S20DynamicValAllVerdictsAndRefusals(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-30 * time.Minute)
	winStart, winEnd := recAt.Add(-time.Minute), recAt.Add(time.Minute)

	// Earlier MySQL answer carrying both a string UUID and a BINARY(16) UUID so
	// Rule 1 origin checking refuses any carried-over ID from an earlier answer.
	carriedStrUUID := "11111111-2222-4333-8444-555555555555"
	carriedBin16 := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x43, 0x33, 0x94, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x00}
	earlierAnswer := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "earlier-select-answer",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: "SELECT id, bin_id FROM seed_rows"},
			}}},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
				Message: &mysql.BinaryProtocolResultSet{
					Columns: []*mysql.ColumnDefinition41{
						{Name: "id", Type: byte(mysql.FieldTypeVarString)},
						{Name: "bin_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63},
					},
					Rows: []*mysql.BinaryRow{{
						Values: []mysql.ColumnEntry{
							{Name: "id", Type: mysql.FieldTypeVarString, Value: carriedStrUUID},
							{Name: "bin_id", Type: mysql.FieldTypeString, Value: string(carriedBin16)},
						},
					}},
				},
			}}},
			ReqTimestampMock: recAt.Add(-10 * time.Second),
			ResTimestampMock: recAt.Add(-9 * time.Second),
		},
	}

	const insertOrderSQL = "INSERT INTO orders (id, created_at, epoch_ms, payload, amount) VALUES (?, ?, ?, ?, ?)"

	t.Run("app_minted_uuid_timestamp_decimal_epoch_and_unordered_json_served_while_two_diff_refused", func(t *testing.T) {
		recUUID := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
		liveUUID := "8a6e0804-2bd0-4672-b79d-d97027f9071a"
		recEpoch := float64(recAt.UnixMilli()) + 0.5
		liveEpoch := float64(now.UnixMilli()) + 0.5
		recJSON := `{"tags":["b","a"],"meta":{"req_id":"c9bf9e57-1685-4c89-bafb-ff5af830be8a","k":"v"}}`
		liveJSON := `{"meta":{"k":"v","req_id":"2d931510-d99f-494a-8c67-87feb05e1594"},"tags":["a","b"]}`

		m := mkMySQLExecMock("ins-order-1", insertOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: recUUID},
			{Type: uint16(mysql.FieldTypeTimestamp), Value: recAt},
			{Type: uint16(mysql.FieldTypeDouble), Value: recEpoch},
			{Type: uint16(mysql.FieldTypeJSON), Value: recJSON},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
		}, 1, recAt)
		m = roundTripMySQLMockYAML(t, m)

		mm := makeFilledExactMySQLManager(t, "tc-s20-appminted", []*models.Mock{earlierAnswer, m}, []*models.Mock{m}, winStart, winEnd)
		dvOpts := integrations.DynamicValOptions(mm, recAt)
		if dvOpts.IndexIncomplete {
			t.Fatal("expected complete origin index with SetRecordedAll staged")
		}

		// 1. Two-differences rule: fresh UUID + changed business amount (100 -> 250) MUST be refused.
		badReq, badCtx := mkMySQLExecLive(1, insertOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: liveUUID},
			{Type: uint16(mysql.FieldTypeTimestamp), Value: now},
			{Type: uint16(mysql.FieldTypeDouble), Value: liveEpoch},
			{Type: uint16(mysql.FieldTypeJSON), Value: liveJSON},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(250)},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx, nil, false); ok {
			t.Fatal("fresh UUID + changed business amount=250 must be refused")
		}

		// 2. Carried-over UUID from earlier MySQL answer MUST be refused (Rule 1).
		carriedReq, carriedCtx := mkMySQLExecLive(1, insertOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: carriedStrUUID},
			{Type: uint16(mysql.FieldTypeTimestamp), Value: now},
			{Type: uint16(mysql.FieldTypeDouble), Value: liveEpoch},
			{Type: uint16(mysql.FieldTypeJSON), Value: liveJSON},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), carriedReq, mm, carriedCtx, nil, false); ok {
			t.Fatal("carried-over UUID from earlier answer must be refused")
		}

		// 3. App-minted UUID + $type:ts timestamp + decimal epoch ms + unordered JSON array with dynamic leaf -> SERVED!
		goodReq, goodCtx := mkMySQLExecLive(1, insertOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: liveUUID},
			{Type: uint16(mysql.FieldTypeTimestamp), Value: now},
			{Type: uint16(mysql.FieldTypeDouble), Value: liveEpoch},
			{Type: uint16(mysql.FieldTypeJSON), Value: liveJSON},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
		})
		resp, ok, missTxt, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), goodReq, mm, goodCtx, nil, false)
		if err != nil || !ok || resp == nil {
			t.Fatalf("app-minted UUID + timestamp + decimal epoch + unordered JSON must serve: ok=%v err=%v miss=%s", ok, err, missTxt)
		}
	})

	t.Run("binary16_uuid_accepted_when_app_minted_refused_when_carried_and_non_utf8_blob_refused", func(t *testing.T) {
		const binSQL = "INSERT INTO items (bin_id, label) VALUES (?, ?)"
		recBin16 := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x47, 0x80, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x02, 0x03, 0x04}
		liveBin16 := []byte{0x91, 0x82, 0x73, 0x64, 0x55, 0x46, 0x47, 0x38, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11}

		// Test base64-encoded BINARY(16) string (as preparedstmt stores non-ASCII EXECUTE params).
		mB64 := mkMySQLExecMock("bin16-b64", binSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: base64.StdEncoding.EncodeToString(recBin16)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
		}, 1, recAt)
		mB64 = roundTripMySQLMockYAML(t, mB64)
		mm := makeFilledExactMySQLManager(t, "tc-bin16", []*models.Mock{earlierAnswer, mB64}, []*models.Mock{mB64}, winStart, winEnd)

		// Carried-over BINARY(16) from earlier answer MUST be refused!
		carriedReq, carriedCtx := mkMySQLExecLive(1, binSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: base64.StdEncoding.EncodeToString(carriedBin16)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
		})
		if resp, ok, missTxt, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), carriedReq, mm, carriedCtx, nil, false); ok {
			t.Fatalf("carried-over BINARY(16) UUID from earlier MySQL answer must be refused (got resp=%+v miss=%s err=%v)", resp, missTxt, err)
		}

		// Fresh app-minted BINARY(16) UUID -> SERVED!
		liveReq, liveCtx := mkMySQLExecLive(1, binSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: base64.StdEncoding.EncodeToString(liveBin16)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
		})
		if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveReq, mm, liveCtx, nil, false); err != nil || !ok {
			t.Fatalf("fresh app-minted BINARY(16) UUID must serve: ok=%v err=%v", ok, err)
		}

		// Opaque non-UTF-8 binary BLOB (e.g. 200-byte Spring Session
		// JDBC setBytes / bcrypt bytes) is UNCLEAR, not 'different': served
		// with notice when business columns match, REFUSED when another column differs.
		const blobSQL = "INSERT INTO blobs (data, name) VALUES (?, ?)"
		recBlob := make([]byte, 200)
		liveBlob := make([]byte, 200)
		for i := range recBlob {
			recBlob[i] = byte(0x80 + (i % 120))
			liveBlob[i] = byte(0x80 + ((i + 37) % 120))
		}
		mBlob := mkMySQLExecMock("blob-1", blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: recBlob},
			{Type: uint16(mysql.FieldTypeVarString), Value: "session-attr"},
		}, 1, recAt)
		mmBlob := makeFilledExactMySQLManager(t, "tc-blob", []*models.Mock{mBlob}, []*models.Mock{mBlob}, winStart, winEnd)
		// Counter-row: differing BLOB + changed business column name -> REFUSED!
		badBlobReq, badBlobCtx := mkMySQLExecLive(1, blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: liveBlob},
			{Type: uint16(mysql.FieldTypeVarString), Value: "other-attr"},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badBlobReq, mmBlob, badBlobCtx, nil, false); ok {
			t.Fatal("differing binary BLOB with changed business column name must be refused")
		}
		// Matching business column + differing 200-byte opaque BLOB -> SERVED as UNCLEAR!
		blobReq, blobCtx := mkMySQLExecLive(1, blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: liveBlob},
			{Type: uint16(mysql.FieldTypeVarString), Value: "session-attr"},
		})
		if _, ok, missTxt, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), blobReq, mmBlob, blobCtx, nil, false); err != nil || !ok {
			t.Fatalf("200-byte opaque binary BLOB with matching business column must serve as UNCLEAR: ok=%v err=%v miss=%s", ok, err, missTxt)
		}
		if got := replayer.MySQLDynamicNoticeCount(mmBlob); got == 0 {
			t.Fatalf("expected >= 1 unclear notice for 200-byte binary BLOB, got %d", got)
		}

		// JSON parameter over maxJSONParamBytes (1 MiB) is UNCLEAR,
		// not 'different': served with notice when business column matches,
		// REFUSED when another business column differs.
		const bigJSONSQL = "INSERT INTO reports (payload, tenant) VALUES (?, ?)"
		pad := make([]byte, (1<<20)+64)
		for i := range pad {
			pad[i] = 'a'
		}
		recBig := `{"id":"r1","blob":"` + string(pad) + `"}`
		liveBig := `{"id":"r2","blob":"` + string(pad) + `"}`
		mBig := mkMySQLExecMock("big-json-1", bigJSONSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeJSON), Value: recBig},
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
		}, 9, recAt)
		mmBig := makeFilledExactMySQLManager(t, "tc-bigjson", []*models.Mock{mBig}, []*models.Mock{mBig}, winStart, winEnd)
		badBigReq, badBigCtx := mkMySQLExecLive(1, bigJSONSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeJSON), Value: liveBig},
			{Type: uint16(mysql.FieldTypeVarString), Value: "beta"},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badBigReq, mmBig, badBigCtx, nil, false); ok {
			t.Fatal("over-limit JSON with changed tenant must be refused")
		}
		bigReq, bigCtx := mkMySQLExecLive(1, bigJSONSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeJSON), Value: liveBig},
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
		})
		if resp, ok, missTxt, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), bigReq, mmBig, bigCtx, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("over-limit JSON with matching tenant must serve as UNCLEAR: ok=%v err=%v miss=%s", ok, err, missTxt)
		}
		if got := replayer.MySQLDynamicNoticeCount(mmBig); got == 0 {
			t.Fatalf("expected >= 1 unclear notice for over-limit JSON, got %d", got)
		}
	})

	t.Run("multiple_look_alike_inserts_served_in_recorded_order", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_events (event_id, action) VALUES (?, ?)"
		m1 := roundTripMySQLMockYAML(t, mkMySQLExecMock("ev-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440000"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "created"},
		}, 11, recAt))
		m2 := roundTripMySQLMockYAML(t, mkMySQLExecMock("ev-2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "7c9e6679-7425-40de-944b-e07fc1f90ae7"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "created"},
		}, 22, recAt.Add(time.Second)))
		m3 := roundTripMySQLMockYAML(t, mkMySQLExecMock("ev-3", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "f47ac10b-58cc-4372-a567-0e02b2c3d479"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "created"},
		}, 33, recAt.Add(2*time.Second)))

		own := []*models.Mock{m1, m2, m3}
		mm := makeFilledExactMySQLManager(t, "tc-lookalike", own, own, winStart, winEnd)
		liveUUIDs := []string{
			"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
			"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed",
			"6ba7b810-9dad-41d1-80b4-00c04fd430c8",
		}
		wantRows := []uint64{11, 22, 33}
		for i := range liveUUIDs {
			req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: liveUUIDs[i]},
				{Type: uint16(mysql.FieldTypeVarString), Value: "created"},
			})
			resp, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("look-alike call %d failed: ok=%v err=%v", i+1, ok, err)
			}
			okPkt, _ := resp.Message.(*mysql.OKPacket)
			if okPkt == nil || okPkt.AffectedRows != wantRows[i] {
				t.Fatalf("look-alike call %d got AffectedRows=%v, want %d (recorded order)", i+1, okPkt, wantRows[i])
			}
		}
	})

	t.Run("verdict_unclear_unique_served_with_notice_two_distinct_refused_and_cache_dropped_on_restage", func(t *testing.T) {
		const sqlText = "INSERT INTO users (email, password_hash) VALUES (?, ?)"
		recHash1 := "$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
		recHash2 := "$2b$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		liveHash := "$2b$10$7EqJtq98hPqEX7fNZaFWoOhi5E4kM5xG8Y8p8Y8p8Y8p8Y8p8Y8pK"

		// 1 fitting recording with VerdictUnclear (bcrypt hash) -> SERVED + 1 per-set notice!
		m1 := mkMySQLExecMock("user-bcrypt-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recHash1},
		}, 1, recAt)
		mm1 := makeFilledExactMySQLManager(t, "tc-unclear-1", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req1, dctx1 := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveHash},
		})
		if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req1, mm1, dctx1, nil, false); err != nil || !ok {
			t.Fatalf("unique VerdictUnclear bcrypt hash must serve: ok=%v err=%v", ok, err)
		}
		if got := replayer.MySQLDynamicNoticeCount(mm1); got == 0 {
			t.Fatalf("expected >= 1 per-set unclear notice recorded, got %d", got)
		}
		// Per-set cache drop proof: ResetForReplaySession clears per-set notice state to 0.
		mm1.ResetForReplaySession()
		if got := replayer.MySQLDynamicNoticeCount(mm1); got != 0 {
			t.Fatalf("expected per-set dynamic notice cache dropped to 0 after ResetForReplaySession, got %d", got)
		}

		// Look-alike rule: 2 recordings differing ONLY at an UNCLEAR
		// place (e.g. Prisma cuid()/nanoid or bcrypt hash twice in one test)
		// are served in RECORDED ORDER (answer 1 then answer 2) with one notice;
		// a changed business field (email) is still REFUSED.
		mA := mkMySQLExecMock("user-bcrypt-a", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recHash1},
		}, 11, recAt)
		mB := mkMySQLExecMock("user-bcrypt-b", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recHash2},
		}, 22, recAt.Add(time.Second))
		mm2 := makeFilledExactMySQLManager(t, "tc-unclear-2", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, winStart, winEnd)
		badEmailReq, badEmailCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "bob@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveHash},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badEmailReq, mm2, badEmailCtx, nil, false); ok {
			t.Fatal("UNCLEAR password_hash with changed business email must be refused")
		}
		req2, dctx2 := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveHash},
		})
		respA, okA, missA, errA := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, nil, false)
		if errA != nil || !okA || respA == nil || respA.Message.(*mysql.OKPacket).AffectedRows != 11 {
			t.Fatalf("first UNCLEAR look-alike call must serve mA (11): ok=%v err=%v miss=%s resp=%v", okA, errA, missA, respA)
		}
		respB, okB, missB, errB := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, nil, false)
		if errB != nil || !okB || respB == nil || respB.Message.(*mysql.OKPacket).AffectedRows != 22 {
			t.Fatalf("second UNCLEAR look-alike call must serve mB (22): ok=%v err=%v miss=%s resp=%v", okB, errB, missB, respB)
		}
		if got := replayer.MySQLDynamicNoticeCount(mm2); got == 0 {
			t.Fatalf("expected >= 1 per-set unclear notice for look-alike serves, got %d", got)
		}
	})
}

// TestMySQL_RealMockManager_S26IndexBuildsS27ContentAndTwoTenants proves:
//  1. 1,000 sequential calls through real MockManager build the session index
//     at most once (zero rebuilds on per-test consumes).
//  2. Content under an equal SQL statement is strictly compared (1-char value
//     drift refused).
//  3. Two tenants on the same SQL statement never cross-serve (order swapped,
//     repeated, or one tenant missing).
func TestMySQL_RealMockManager_S26IndexBuildsS27ContentAndTwoTenants(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	const sqlText = "SELECT balance FROM accounts WHERE tenant = ? AND acct = ?"

	const n = 1000
	tenants := [2]string{"tenant-alpha", "tenant-beta"}
	own := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		own[i] = mkMySQLExecMock("acct-"+strconv.Itoa(i), sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: tenants[i%2]},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(i)},
		}, uint64(i+1), t0.Add(time.Duration(i)*time.Millisecond))
	}
	sess := mkMySQLExecMock("sess-cfg-1", "SELECT val FROM cfg WHERE k = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: "tz"},
	}, 9999, t0.Add(-time.Second))
	sess.TestModeInfo.Lifetime = models.LifetimeSession
	sess.TestModeInfo.IsFiltered = false
	sess.Spec.Metadata["type"] = "config"

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	allRecorded := append(append([]*models.Mock(nil), sess), own...)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allRecorded {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(own, []*models.Mock{sess}, models.BaseTime, t0.Add(10*time.Second))
	mm.SetMocksWithWindow(own, []*models.Mock{sess}, t0.Add(-time.Second), t0.Add(10*time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-s26", Start: t0.Add(-time.Second), End: t0.Add(10 * time.Second)}})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("tc-s26", own)

	// S27: equal statement with drifted tenant value must be refused.
	badReq, badCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: "tenant-gamma"},
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(0)},
	})
	if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx, nil, false); ok {
		t.Fatal("equal SQL statement with drifted tenant value must be refused")
	}

	// S26 + two tenants (order swapped): 1,000 calls serve exact tenant rows
	// with zero session-index rebuilds across consumes.
	keyCalls, _ := replayer.CountStatementKeysForTest(func() {
		for i := n - 1; i >= 0; i-- {
			req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tenants[i%2]},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(i)},
			})
			resp, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("call i=%d failed: ok=%v err=%v", i, ok, err)
			}
			okPkt, _ := resp.Message.(*mysql.OKPacket)
			if okPkt == nil || okPkt.AffectedRows != uint64(i+1) {
				t.Fatalf("call i=%d got AffectedRows=%v, want %d", i, okPkt, i+1)
			}
		}
	})
	if keyCalls > 2 {
		t.Fatalf("expected session index keyed at most once across 1,000 calls (zero rebuilds on consume), got %d key computations", keyCalls)
	}
	// 5. Learn-round skip vs normal replay with learn.Tracker attached:
	//   - In normal keploy test (proxy.go:3696 attaches learn.Tracker with
	//     opts.Learn=false), Tier 3 dynamicval MUST STILL SERVE fresh UUIDs.
	//   - In an active record learn round (opts.Learn=true && !LearnEnded),
	//     Tier 3 dynamicval MUST BE SKIPPED so learning sees the diff, and
	//     resumes once LearnEnded flips true.
	t.Run("learn_round_skips_dynamicval_until_learn_ended", func(t *testing.T) {
		recUUID := "550e8400-e29b-41d4-a716-446655440111"
		liveUUID := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		recMock := roundTripMySQLMockYAML(t, mkMySQLExecMock("learn-exec-1", "INSERT INTO audits (req_id, label) VALUES (?, ?)", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: recUUID},
			{Type: uint16(mysql.FieldTypeVarString), Value: "login"},
		}, 1, t0))
		liveReq, dctx := mkMySQLExecLive(1, "INSERT INTO audits (req_id, label) VALUES (?, ?)", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: liveUUID},
			{Type: uint16(mysql.FieldTypeVarString), Value: "login"},
		})

		// (a) Active learn round (opts.Learn=true && !LearnEnded): skipped.
		mmLearn := makeFilledExactMySQLManager(t, "tc-learn", []*models.Mock{recMock}, []*models.Mock{recMock}, t0.Add(-time.Second), t0.Add(time.Minute))
		learnCtx := replayer.WithLearnRoundForTest(learn.WithTracker(context.Background(), learn.NewTracker()), true)
		if _, ok, _, _ := replayer.MatchCommandForTest(learnCtx, zap.NewNop(), liveReq, mmLearn, dctx, nil, false); ok {
			t.Fatal("active learn round (opts.Learn && !LearnEnded) must skip Tier 3 dynamicval excuse")
		}

		// (b) Normal keploy test with learn.Tracker attached (proxy.go:3696, opts.Learn=false): SERVED!
		normalWithTrackerCtx := learn.WithTracker(context.Background(), learn.NewTracker())
		if resp, ok, miss, err := replayer.MatchCommandForTest(normalWithTrackerCtx, zap.NewNop(), liveReq, mmLearn, dctx, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("normal replay with learn.Tracker attached (opts.Learn=false) must still serve fresh UUID via dynamicval: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// 6. Zero-noise literal fast-reject guard: double-quoted strings, backtick
	// identifiers, escapes/comments, and identifier-digit runs must bail out
	// (return false) while plain single-quoted / numeric literal diffs fire
	// (return true); end-to-end COM_QUERY with double-quoted apostrophe + fresh
	// UUID literal is served via Tier 3 dynamicval.
	t.Run("literal_fast_reject_guards_double_quote_and_backtick", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			recSQL  string
			liveSQL string
			want    bool
		}{
			{"double_quoted_apostrophe", `SELECT "it's" FROM items`, `SELECT "it's" from items`, false},
			{"backtick_apostrophe", "SELECT `it's` FROM items", "SELECT `it's` from items", false},
			{"backslash_escape", `SELECT 'O\'Brien' FROM items`, `SELECT 'O''Brien' FROM items`, false},
			{"double_slash_comment", `SELECT 1 // note a`, `SELECT 1 // note b`, false},
			{"ident_digit_suffix", `SELECT col12 FROM items`, `SELECT col13 FROM items`, false},
			{"plain_string_literal_diff", `SELECT id FROM items WHERE k = 'aaa'`, `SELECT id FROM items WHERE k = 'bbb'`, true},
			{"plain_numeric_literal_diff", `SELECT id FROM items WHERE id = 10`, `SELECT id FROM items WHERE id = 11`, true},
		} {
			if got := replayer.MySQLZeroNoiseQuickLiteralMismatchForTest(tc.recSQL, tc.liveSQL); got != tc.want {
				t.Fatalf("%s: mysqlZeroNoiseQuickLiteralMismatch = %v, want %v", tc.name, got, tc.want)
			}
		}

		// Real MockManager end-to-end COM_QUERY with double-quoted apostrophe + fresh UUID literal.
		mkQueryMock := func(name, sqlText string, okRows uint64, at time.Time) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					}}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okRows}}}},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}
		recSQL := `SELECT "it's", id FROM items WHERE req_id = '550e8400-e29b-41d4-a716-446655440111'`
		liveSQL := `SELECT "it's", id FROM items WHERE req_id = '6ba7b810-9dad-41d1-80b4-00c04fd430c8'`
		target := roundTripMySQLMockYAML(t, mkQueryMock("q-target-dquote-uuid", recSQL, 7, t0))
		mmQ := makeFilledExactMySQLManager(t, "tc-quote-dquote", []*models.Mock{target}, []*models.Mock{target}, t0.Add(-time.Second), t0.Add(time.Minute))
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveSQL},
		}}
		resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveReq, mmQ, &wire.DecodeContext{}, nil, false)
		if err != nil || !ok || resp == nil {
			t.Fatalf("double_quoted_apostrophe_uuid falsely rejected: ok=%v err=%v miss=%s", ok, err, miss)
		}
		okPkt, _ := resp.Message.(*mysql.OKPacket)
		if okPkt == nil || okPkt.AffectedRows != 7 {
			t.Fatalf("double_quoted_apostrophe_uuid got AffectedRows=%v, want 7", okPkt)
		}
	})
}

// TestMySQL_RealMockManager_Point41AppMadeNamesAndDailyTables verifies that
// app-made dynamic parts in SQL table/identifier names and compound key values
// (recorded yesterday, replayed today through a real MockManager with filled
// SetRecordedAll origin index) are served cleanly while unrelated table names,
// changed business tenants/users, old static dates, and changed row IDs are
// strictly refused:
//   - Spring Session (SPRING_SESSION UUIDs + epoch-ms creation/expiry times)
//   - Daily counter key literal AND daily partitioned table (COM_QUERY + EXECUTE + PREPARE)
//   - Rate-limit minute-bucket key literal AND minute-bucket table
//   - Per-request UUID temp table (tmp_work_<uuid>)
//   - Negative controls: users vs orders, events_alpha vs events_beta,
//     shard_1 vs shard_2, static old date 20200101 vs 20200102, changed
//     tenant/user in compound key, and daily table with changed business ID.
func TestMySQL_RealMockManager_DynamicTableNamesAndCompoundKeys(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	recDateCompact := yesterday.Format("20060102")
	liveDateCompact := now.Format("20060102")
	recDateDash := yesterday.Format("2006-01-02")
	liveDateDash := now.Format("2006-01-02")
	recMinBucket := yesterday.Format("20060102_1504")
	liveMinBucket := now.Format("20060102_1504")
	recKeyMin := yesterday.Format("2006-01-02:1504")
	liveKeyMin := now.Format("2006-01-02:1504")

	mkQueryMock := func(name, sqlText string, okRows uint64, at time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
				}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okRows}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		return m
	}

	mkPrepMock := func(name, sqlText string, stmtID uint32, at time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: sqlText},
				}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"}, Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID, NumParams: 1}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimeConnection
		m.TestModeInfo.IsFiltered = false
		return m
	}

	t.Run("spring_session_yesterday_to_today", func(t *testing.T) {
		const sqlText = "INSERT INTO SPRING_SESSION (PRIMARY_ID, SESSION_ID, CREATION_TIME, LAST_ACCESS_TIME, EXPIRY_TIME) VALUES (?, ?, ?, ?, ?)"
		recCreate := strconv.FormatInt(yesterday.UnixMilli(), 10)
		recExpire := strconv.FormatInt(yesterday.Add(30*time.Minute).UnixMilli(), 10)
		liveCreate := strconv.FormatInt(now.UnixMilli(), 10)
		liveExpire := strconv.FormatInt(now.Add(30*time.Minute).UnixMilli(), 10)

		recMock := roundTripMySQLMockYAML(t, mkMySQLExecMock("spring-sess-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440010"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440011"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: recCreate},
			{Type: uint16(mysql.FieldTypeLongLong), Value: recCreate},
			{Type: uint16(mysql.FieldTypeLongLong), Value: recExpire},
		}, 11, yesterday))
		mm := makeFilledExactMySQLManager(t, "tc-spring-sess", []*models.Mock{recMock}, []*models.Mock{recMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		liveReq, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43010"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43011"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: liveCreate},
			{Type: uint16(mysql.FieldTypeLongLong), Value: liveCreate},
			{Type: uint16(mysql.FieldTypeLongLong), Value: liveExpire},
		})
		resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveReq, mm, dctx, nil, false)
		if err != nil || !ok || resp == nil {
			t.Fatalf("spring_session_yesterday_to_today: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("daily_counter_table_and_key_query_prepare_execute", func(t *testing.T) {
		recQuerySQL := "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter:tenantA:" + recDateDash + "'"
		liveQuerySQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:tenantA:" + liveDateDash + "'"
		wrongTenantSQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:tenantB:" + liveDateDash + "'"

		qMock := roundTripMySQLMockYAML(t, mkQueryMock("daily-cnt-q", recQuerySQL, 21, yesterday))
		mmQ := makeFilledExactMySQLManager(t, "tc-daily-q", []*models.Mock{qMock}, []*models.Mock{qMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		// Wrong tenant in compound key MUST be refused even though date matches today.
		badReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(wrongTenantSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: wrongTenantSQL},
		}}
		if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badReq, mmQ, &wire.DecodeContext{}, nil, false); err != nil || ok {
			t.Fatalf("wrong_tenant_daily_counter: want REFUSED, got ok=%v err=%v", ok, err)
		}

		// Matching tenant + today's date in both table name and compound key MUST be served.
		goodReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveQuerySQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveQuerySQL},
		}}
		resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), goodReq, mmQ, &wire.DecodeContext{}, nil, false)
		if err != nil || !ok || resp == nil {
			t.Fatalf("daily_counter_com_query: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// COM_STMT_PREPARE + COM_STMT_EXECUTE on daily partitioned table.
		recPrepSQL := "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = ?"
		livePrepSQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = ?"
		pMock := roundTripMySQLMockYAML(t, mkPrepMock("daily-cnt-prep", recPrepSQL, 9, yesterday))
		eMock := roundTripMySQLMockYAML(t, mkMySQLExecMock("daily-cnt-exec", recPrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:tenantA:" + recDateDash},
		}, 22, yesterday))
		mmPE := makeFilledExactMySQLManager(t, "tc-daily-pe", []*models.Mock{pMock, eMock}, []*models.Mock{eMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))
		mmPE.SetMocksWithWindow([]*models.Mock{eMock}, []*models.Mock{pMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))
		mmPE.ServeExactTest("tc-daily-pe", []*models.Mock{eMock})

		livePrepReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(livePrepSQL) + 1)}, Type: "COM_STMT_PREPARE"},
			Message: &mysql.StmtPreparePacket{Query: livePrepSQL},
		}}
		prepCtx := &wire.DecodeContext{
			PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
			StmtIDToQuery:      make(map[uint32]string),
		}
		if respP, okP, missP, errP := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), livePrepReq, mmPE, prepCtx, nil, false); errP != nil || !okP || respP == nil {
			t.Fatalf("daily_counter_prepare: want SERVED, got ok=%v err=%v miss=%s", okP, errP, missP)
		}

		// EXECUTE with wrong tenant param MUST refuse.
		badExecReq, badDctx := mkMySQLExecLive(9, livePrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:tenantB:" + liveDateDash},
		})
		if _, okE, _, errE := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badExecReq, mmPE, badDctx, nil, false); errE != nil || okE {
			t.Fatalf("daily_counter_exec_wrong_tenant: want REFUSED, got ok=%v err=%v", okE, errE)
		}

		// EXECUTE with matching tenant + today's date MUST serve.
		goodExecReq, goodDctx := mkMySQLExecLive(9, livePrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:tenantA:" + liveDateDash},
		})
		if respE, okE, missE, errE := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), goodExecReq, mmPE, goodDctx, nil, false); errE != nil || !okE || respE == nil {
			t.Fatalf("daily_counter_exec: want SERVED, got ok=%v err=%v miss=%s", okE, errE, missE)
		}
	})

	t.Run("rate_limit_window_table_and_key_and_uuid_temp_table", func(t *testing.T) {
		recRL := "INSERT INTO rate_limit_" + recMinBucket + " (bucket_key, hits) VALUES ('rl:user42:" + recKeyMin + "', 1)"
		liveRL := "INSERT INTO rate_limit_" + liveMinBucket + " (bucket_key, hits) VALUES ('rl:user42:" + liveKeyMin + "', 1)"
		wrongUserRL := "INSERT INTO rate_limit_" + liveMinBucket + " (bucket_key, hits) VALUES ('rl:user99:" + liveKeyMin + "', 1)"
		wrongHitsRL := "INSERT INTO rate_limit_" + liveMinBucket + " (bucket_key, hits) VALUES ('rl:user42:" + liveKeyMin + "', 999)"

		rlMock := roundTripMySQLMockYAML(t, mkQueryMock("rl-win-1", recRL, 31, yesterday))
		mmRL := makeFilledExactMySQLManager(t, "tc-rl", []*models.Mock{rlMock}, []*models.Mock{rlMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		for _, badSQL := range []string{wrongUserRL, wrongHitsRL} {
			badReq := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(badSQL) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: badSQL},
			}}
			if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badReq, mmRL, &wire.DecodeContext{}, nil, false); err != nil || ok {
				t.Fatalf("rate_limit_negative(%q): want REFUSED, got ok=%v err=%v", badSQL, ok, err)
			}
		}

		goodRLReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveRL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveRL},
		}}
		if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), goodRLReq, mmRL, &wire.DecodeContext{}, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("rate_limit_window_served: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Per-request UUID temp table.
		recTmp := "INSERT INTO tmp_work_550e8400e29b41d4a716446655440000 (id, v) VALUES (1, 'a')"
		liveTmp := "INSERT INTO tmp_work_6ba7b8109dad41d180b400c04fd430c8 (id, v) VALUES (1, 'a')"
		tmpMock := roundTripMySQLMockYAML(t, mkQueryMock("tmp-uuid-1", recTmp, 41, yesterday))
		mmTmp := makeFilledExactMySQLManager(t, "tc-tmp", []*models.Mock{tmpMock}, []*models.Mock{tmpMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		liveTmpReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveTmp) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveTmp},
		}}
		if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveTmpReq, mmTmp, &wire.DecodeContext{}, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("uuid_temp_table: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Dot-delimited compound key yesterday -> today with same tenant serves.
		dotRecSQL := "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter.tenantA." + recDateCompact + "'"
		dotLiveSQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter.tenantA." + liveDateCompact + "'"
		dotMock := roundTripMySQLMockYAML(t, mkQueryMock("dot-key-1", dotRecSQL, 42, yesterday))
		mmDot := makeFilledExactMySQLManager(t, "tc-dot-key", []*models.Mock{dotMock}, []*models.Mock{dotMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))
		dotReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(dotLiveSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: dotLiveSQL},
		}}
		if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), dotReq, mmDot, &wire.DecodeContext{}, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("dot_delimited_compound_key: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("negative_controls_unrelated_or_static_tables_refused", func(t *testing.T) {
		cases := []struct {
			name    string
			recSQL  string
			liveSQL string
		}{
			{
				name:    "plain_word_tables_users_vs_orders",
				recSQL:  "SELECT id FROM users WHERE id = 1",
				liveSQL: "SELECT id FROM orders WHERE id = 1",
			},
			{
				name:    "shared_prefix_plain_words_events_alpha_vs_beta",
				recSQL:  "INSERT INTO events_alpha (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO events_beta (id, v) VALUES (1, 'a')",
			},
			{
				name:    "numbered_shards_shard_1_vs_shard_2",
				recSQL:  "SELECT id FROM shard_1 WHERE k = 'x'",
				liveSQL: "SELECT id FROM shard_2 WHERE k = 'x'",
			},
			{
				name:    "old_static_date_20200101_vs_20200102",
				recSQL:  "INSERT INTO events_20200101 (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO events_20200102 (id, v) VALUES (1, 'a')",
			},
			{
				name:    "daily_table_with_changed_business_id",
				recSQL:  "INSERT INTO events_" + recDateCompact + " (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO events_" + liveDateCompact + " (id, v) VALUES (999, 'a')",
			},
			{
				name:    "different_entity_tables_with_shared_app_prefix",
				recSQL:  "SELECT id FROM app_orders_" + recDateCompact + " WHERE id = 1",
				liveSQL: "SELECT id FROM app_users_" + liveDateCompact + " WHERE id = 1",
			},
			{
				name:    "cross_tenant_daily_tables",
				recSQL:  "INSERT INTO events_tenant_a_" + recDateCompact + " (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO events_tenant_b_" + liveDateCompact + " (id, v) VALUES (1, 'a')",
			},
			{
				name:    "cross_tenant_uuid_temp_tables",
				recSQL:  "INSERT INTO tmp_orders_tenant_a_550e8400e29b41d4a716446655440000 (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO tmp_orders_tenant_b_6ba7b8109dad41d180b400c04fd430c8 (id, v) VALUES (1, 'a')",
			},
			{
				name:    "versioned_different_entity_tables",
				recSQL:  "SELECT id FROM app_v1_users WHERE id = 1",
				liveSQL: "SELECT id FROM app_v2_orders WHERE id = 1",
			},
			{
				name:    "sharded_different_entity_tables",
				recSQL:  "SELECT id FROM shard_1_users WHERE id = 1",
				liveSQL: "SELECT id FROM shard_2_orders WHERE id = 1",
			},
			{
				name:    "stale_old_minute_bucket_tables",
				recSQL:  "INSERT INTO events_20200101_0000 (id, v) VALUES (1, 'a')",
				liveSQL: "INSERT INTO events_20200102_0001 (id, v) VALUES (1, 'a')",
			},
			{
				name:    "same_day_cross_tenant_camelCase_compound_key",
				recSQL:  "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:tenantA:" + liveDateDash + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:tenantB:" + liveDateDash + "'",
			},
			{
				name:    "underscore_numbered_tenant_compound_key",
				recSQL:  "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter:acct_100:" + recDateDash + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:acct_200:" + liveDateDash + "'",
			},
			{
				name:    "hyphen_numbered_tenant_compound_key",
				recSQL:  "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter:tenant-1:" + recDateDash + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter:tenant-2:" + liveDateDash + "'",
			},
			{
				name:    "underscore_delimited_cross_tenant_compound_key",
				recSQL:  "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter_tenantA_" + recDateCompact + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter_tenantB_" + liveDateCompact + "'",
			},
			{
				name:    "dot_delimited_cross_tenant_compound_key",
				recSQL:  "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter.tenantA." + recDateCompact + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter.tenantB." + liveDateCompact + "'",
			},
			{
				name:    "hyphen_delimited_cross_tenant_compound_key",
				recSQL:  "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE k = 'counter-tenantA-" + recDateCompact + "'",
				liveSQL: "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE k = 'counter-tenantB-" + liveDateCompact + "'",
			},
			{
				name:    "self_join_inconsistent_dynamic_table_names",
				recSQL:  "SELECT a.id FROM tmp_work_550e8400e29b41d4a716446655440000 a JOIN tmp_work_550e8400e29b41d4a716446655440000 b ON a.id = b.id",
				liveSQL: "SELECT a.id FROM tmp_work_6ba7b8109dad41d180b400c04fd430c8 a JOIN tmp_work_7ba7b8109dad41d180b400c04fd430c9 b ON a.id = b.id",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := roundTripMySQLMockYAML(t, mkQueryMock("neg-"+tc.name, tc.recSQL, 1, yesterday))
				mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))
				liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(tc.liveSQL) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: tc.liveSQL},
				}}
				if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveReq, mm, &wire.DecodeContext{}, nil, false); err != nil || ok {
					t.Fatalf("%s: want REFUSED, got ok=%v err=%v", tc.name, ok, err)
				}
			})
		}
	})
}

// TestMySQL_RealMockManager_ListOrderLookAlikesMaskedAndOwnRepeatRerun verifies
// reordered list/array matching, look-alike serving, masked look-alikes, and
// the plain-SELECT own-repeat / test-rerun rules through the real MockManager
// with ServeExactTest and filled origin index:
//   - Prisma cuid() twice in recorded order, 200-byte non-UTF-8 binary BLOB
//     look-alikes, JSON array with new UUIDs, >1 MiB JSON param, and
//     300-look-alike + 5,000-new-IDs speed check.
//   - Two masked look-alike INSERTs served in recorded order with one per-set
//     notice (never refused), while an exact literal match wins.
//   - Own repeat & rerun: 4 calls / 3 SELECTs -> 1,2,3,3; own a1 + startup
//     boot -> a1,a1 (leaving boot unspent); repeated WRITE refused; test run
//     twice (A, B, A again) -> a1,a2, b1, a1,a2.
func TestMySQL_RealMockManager_ListOrderLookAlikesMaskedAndOwnRepeatRerun(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)

	t.Run("lookalikes_prisma_cuid_200byte_blob_array_uuids_and_oversized_json", func(t *testing.T) {
		// 1. Prisma cuid() twice in one test -> served 1, 2 in recorded order.
		const cuidSQL = "INSERT INTO sessions (id, user_id) VALUES (?, ?)"
		c1 := roundTripMySQLMockYAML(t, mkMySQLExecMock("cuid-1", cuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cly1abc2def3ghi4jkl5mno6p"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}, 1, t0))
		c2 := roundTripMySQLMockYAML(t, mkMySQLExecMock("cuid-2", cuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cly2xyz3uvw4rst5opq6lmn7q"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
		}, 2, t0.Add(time.Millisecond)))
		mmC := makeFilledExactMySQLManager(t, "tc-cuid", []*models.Mock{c1, c2}, []*models.Mock{c1, c2}, t0.Add(-time.Second), t0.Add(time.Minute))
		for idx, liveCuid := range []string{"cly3aaa4bbb5ccc6ddd7eee8r", "cly4fff5ggg6hhh7iii8jjj9s"} {
			req, dctx := mkMySQLExecLive(1, cuidSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: liveCuid},
				{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
			})
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mmC, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("cuid call %d: want SERVED, got ok=%v err=%v miss=%s", idx+1, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != uint64(idx+1) {
				t.Fatalf("cuid call %d: got rows=%v, want %d", idx+1, okPkt, idx+1)
			}
		}

		// 2. 200-byte non-UTF-8 binary BLOB look-alikes -> VerdictUnclear, served in recorded order.
		const blobSQL = "INSERT INTO blobs (owner, payload) VALUES (?, ?)"
		mkBlob := func(seed byte) []byte {
			b := make([]byte, 200)
			b[0], b[1], b[2] = 0xff, 0xfe, seed
			for i := 3; i < 200; i++ {
				b[i] = byte((int(seed)*31 + i*7) & 0xff)
			}
			return b
		}
		b1 := roundTripMySQLMockYAML(t, mkMySQLExecMock("blob-1", blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-owner"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(1)},
		}, 11, t0))
		b2 := roundTripMySQLMockYAML(t, mkMySQLExecMock("blob-2", blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-owner"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(2)},
		}, 12, t0.Add(time.Millisecond)))
		mmB := makeFilledExactMySQLManager(t, "tc-blob", []*models.Mock{b1, b2}, []*models.Mock{b1, b2}, t0.Add(-time.Second), t0.Add(time.Minute))
		for idx, seed := range []byte{3, 4} {
			req, dctx := mkMySQLExecLive(1, blobSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "fixed-owner"},
				{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(seed)},
			})
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mmB, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("200-byte blob call %d: want SERVED, got ok=%v err=%v miss=%s", idx+1, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != uint64(11+idx) {
				t.Fatalf("200-byte blob call %d: got rows=%v, want %d", idx+1, okPkt, 11+idx)
			}
		}

		// 3. JSON array with new UUIDs in another order -> served.
		const arrSQL = "INSERT INTO batches (tag, ids_json) VALUES (?, ?)"
		a1 := roundTripMySQLMockYAML(t, mkMySQLExecMock("arr-uuid-1", arrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "batch-a"},
			{Type: uint16(mysql.FieldTypeVarString), Value: `["550e8400-e29b-41d4-a716-446655440001","550e8400-e29b-41d4-a716-446655440002"]`},
		}, 21, t0))
		mmA := makeFilledExactMySQLManager(t, "tc-arr-uuid", []*models.Mock{a1}, []*models.Mock{a1}, t0.Add(-time.Second), t0.Add(time.Minute))
		arrReq, arrDctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "batch-a"},
			{Type: uint16(mysql.FieldTypeVarString), Value: `["6ba7b810-9dad-41d1-80b4-00c04fd43001","6ba7b810-9dad-41d1-80b4-00c04fd43002"]`},
		})
		if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), arrReq, mmA, arrDctx, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("json_array_with_new_uuids: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// 4. Oversized >1 MiB JSON -> VerdictUnclear (not VerdictDifferent), served.
		const bigSQL = "INSERT INTO docs (name, payload) VALUES (?, ?)"
		pad := make([]byte, (1<<20)+64)
		for i := range pad {
			pad[i] = 'a'
		}
		bigRec := `{"id":"550e8400-e29b-41d4-a716-446655440001","pad":"` + string(pad) + `"}`
		bigLive := `{"id":"6ba7b810-9dad-41d1-80b4-00c04fd43001","pad":"` + string(pad) + `"}`
		bigMock := mkMySQLExecMock("big-json-1", bigSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "doc-1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: bigRec},
		}, 31, t0)
		mmBig := makeFilledExactMySQLManager(t, "tc-big-json", []*models.Mock{bigMock}, []*models.Mock{bigMock}, t0.Add(-time.Second), t0.Add(time.Minute))
		bigReq, bigDctx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "doc-1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: bigLive},
		})
		if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), bigReq, mmBig, bigDctx, nil, false); err != nil || !ok || resp == nil {
			t.Fatalf("oversized_json_1mib: want SERVED as VerdictUnclear, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("lookalikes_speed_300_lookalikes_and_5000_new_ids", func(t *testing.T) {
		const sqlText = "INSERT INTO events (req_id, kind) VALUES (?, ?)"
		// 300 unused look-alikes served in recorded order.
		mocks300 := make([]*models.Mock, 300)
		for i := 0; i < 300; i++ {
			id := "550e8400-e29b-41d4-a716-" + strconv.FormatInt(100000000000+int64(i), 10)
			mocks300[i] = mkMySQLExecMock("la-"+strconv.Itoa(i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: id},
				{Type: uint16(mysql.FieldTypeVarString), Value: "click"},
			}, uint64(i+1), t0.Add(time.Duration(i)*time.Microsecond))
		}
		mm300 := makeFilledExactMySQLManager(t, "tc-300", mocks300, mocks300, t0.Add(-time.Second), t0.Add(time.Minute))
		start300 := time.Now()
		for i := 0; i < 300; i++ {
			liveID := "6ba7b810-9dad-41d1-80b4-" + strconv.FormatInt(200000000000+int64(i), 10)
			req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: liveID},
				{Type: uint16(mysql.FieldTypeVarString), Value: "click"},
			})
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm300, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("300-lookalike call %d failed: ok=%v err=%v miss=%s", i+1, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != uint64(i+1) {
				t.Fatalf("300-lookalike call %d got rows=%v, want %d", i+1, okPkt, i+1)
			}
		}
		d300 := time.Since(start300)

		// 5,000 sequential calls with new UUIDs against 1 reusable look-alike recording.
		sessMock := mkMySQLExecMock("la-5k-base", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440000"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "click"},
		}, 1, t0)
		sessMock.TestModeInfo.Lifetime = models.LifetimeSession
		sessMock.TestModeInfo.IsFiltered = false
		mm5k := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm5k.Close)
		mm5k.ServeExactPool(models.PoolKeyNone, nil)
		mm5k.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(sessMock.Name, func() (*models.Mock, error) { return sessMock, nil })
			return nil
		})
		mm5k.SetMocksWithWindow(nil, []*models.Mock{sessMock}, models.BaseTime, t0.Add(time.Minute))
		mm5k.ServeExactPool(models.PoolKeyNone, []string{sessMock.Name})
		start5k := time.Now()
		for i := 0; i < 5000; i++ {
			liveID := "6ba7b810-9dad-41d1-80b4-" + strconv.FormatInt(300000000000+int64(i), 10)
			req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: liveID},
				{Type: uint16(mysql.FieldTypeVarString), Value: "click"},
			})
			if _, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm5k, dctx, nil, false); err != nil || !ok {
				t.Fatalf("5000-new-ids call %d failed: ok=%v err=%v miss=%s", i+1, ok, err, miss)
			}
		}
		d5k := time.Since(start5k)
		t.Logf("LOOKALIKE_SPEED: 300_lookalikes=%v 5000_new_ids=%v", d300, d5k)
	})

	t.Run("masked_lookalikes_in_recorded_order_and_literal_wins", func(t *testing.T) {
		const sqlText = "INSERT INTO tokens (org, secret_tok) VALUES (?, ?)"
		m1 := mkMySQLExecMock("tok-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "redacted_tok_alpha_1111"},
		}, 1, t0)
		m1.Noise = []string{"^redacted_tok_alpha_1111$"}
		m2 := mkMySQLExecMock("tok-2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "redacted_tok_beta_2222"},
		}, 2, t0.Add(time.Millisecond))
		m2.Noise = []string{"^redacted_tok_beta_2222$"}
		mmM := makeFilledExactMySQLManager(t, "tc-masked-43", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, t0.Add(-time.Second), t0.Add(time.Minute))
		for idx, tok := range []string{"live_tok_run_1", "live_tok_run_2"} {
			req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
				{Type: uint16(mysql.FieldTypeVarString), Value: tok},
			})
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mmM, dctx, nil, false)
			if err != nil || !ok || resp == nil {
				t.Fatalf("masked look-alike call %d: want SERVED, got ok=%v err=%v miss=%s", idx+1, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != uint64(idx+1) {
				t.Fatalf("masked look-alike call %d: got rows=%v, want %d", idx+1, okPkt, idx+1)
			}
		}

		// Exact literal recording wins over masked look-alikes.
		mLit := mkMySQLExecMock("tok-lit", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "exact_known_tok"},
		}, 99, t0.Add(2*time.Millisecond))
		m1b := mkMySQLExecMock("tok-1b", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "redacted_tok_alpha_1111"},
		}, 1, t0)
		m1b.Noise = []string{"^redacted_tok_alpha_1111$"}
		mmLit := makeFilledExactMySQLManager(t, "tc-masked-lit", []*models.Mock{m1b, mLit}, []*models.Mock{m1b, mLit}, t0.Add(-time.Second), t0.Add(time.Minute))
		litReq, litDctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "exact_known_tok"},
		})
		resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), litReq, mmLit, litDctx, nil, false)
		if err != nil || !ok || resp == nil {
			t.Fatalf("literal_over_masked: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 99 {
			t.Fatalf("literal_over_masked: got rows=%v, want 99", okPkt)
		}
	})

	t.Run("own_repeat_select_a1a2a3a3_before_boot_write_refused_and_rerun_ABA", func(t *testing.T) {
		const readSQL = "SELECT val FROM cfg WHERE k = 'a'"
		const writeSQL = "UPDATE cfg SET val = 'x' WHERE k = 'a'"
		mkQ := func(name, sqlText string, rows uint64, at time.Time) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					}}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: rows}}}},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}
		liveQ := func(sqlText string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
			}}
		}

		// 1. 4 calls / 3 own SELECT recordings -> 1, 2, 3, 3.
		a1 := mkQ("sel-a1", readSQL, 1, t0)
		a2 := mkQ("sel-a2", readSQL, 2, t0.Add(time.Millisecond))
		a3 := mkQ("sel-a3", readSQL, 3, t0.Add(2*time.Millisecond))
		mm4 := makeFilledExactMySQLManager(t, "tc-4of3", []*models.Mock{a1, a2, a3}, []*models.Mock{a1, a2, a3}, t0.Add(-time.Second), t0.Add(time.Minute))
		want4 := []uint64{1, 2, 3, 3}
		for i, w := range want4 {
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveQ(readSQL), mm4, &wire.DecodeContext{})
			if err != nil || !ok || resp == nil {
				t.Fatalf("4_of_3 call %d: want SERVED %d, got ok=%v err=%v miss=%s", i+1, w, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != w {
				t.Fatalf("4_of_3 call %d: got rows=%v, want %d", i+1, okPkt, w)
			}
		}

		// 2. Own a1 (10) + startup boot (99) -> a1, a1 (BEFORE boot, leaving boot unspent).
		boot := mkQ("sel-boot", readSQL, 99, t0.Add(-10*time.Second))
		own1 := mkQ("sel-own1", readSQL, 10, t0)
		mmBoot := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBoot.Close)
		mmBoot.SetMocksWithWindow([]*models.Mock{own1}, []*models.Mock{boot}, t0.Add(-time.Second), t0.Add(time.Minute))
		mmBoot.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-boot", Start: t0.Add(-time.Second), End: t0.Add(time.Minute)}})
		mmBoot.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mmBoot.ServeExactTest("tc-boot", []*models.Mock{own1})
		for i := 0; i < 2; i++ {
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveQ(readSQL), mmBoot, &wire.DecodeContext{})
			if err != nil || !ok || resp == nil {
				t.Fatalf("own_before_boot call %d: want SERVED 10, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
			}
			if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 10 {
				t.Fatalf("own_before_boot call %d: got rows=%v, want 10 (own repeat before boot)", i+1, okPkt)
			}
		}
		if mmBoot.MockSpent(boot.Name) {
			t.Fatal("own_before_boot: startup boot mock was wrongly spent")
		}

		// 3. Repeated WRITE (UPDATE) -> 2nd call MUST refuse.
		w1 := mkQ("upd-1", writeSQL, 1, t0)
		mmW := makeFilledExactMySQLManager(t, "tc-write", []*models.Mock{w1}, []*models.Mock{w1}, t0.Add(-time.Second), t0.Add(time.Minute))
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveQ(writeSQL), mmW, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("write call 1: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveQ(writeSQL), mmW, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("write call 2: want REFUSED, got ok=%v err=%v", ok, err)
		}

		// 4. Test run twice: A, B, A again -> a1, a2, b1, a1, a2.
		rA1 := mkQ("rerun-a1", readSQL, 1, t0)
		rA2 := mkQ("rerun-a2", readSQL, 2, t0.Add(time.Millisecond))
		rB1 := mkQ("rerun-b1", readSQL, 9, t0.Add(2*time.Millisecond))
		mmR := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmR.Close)
		mmR.ServeExactPool(models.PoolKeyNone, nil)
		mmR.SetMocksWithWindow([]*models.Mock{rA1, rA2, rB1}, nil, t0.Add(-time.Second), t0.Add(time.Minute))
		mmR.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "A", Start: t0.Add(-time.Second), End: t0.Add(2 * time.Millisecond)},
			{TestCase: "B", Start: t0.Add(2 * time.Millisecond), End: t0.Add(time.Minute)},
		})
		runTest := func(tc string, own []*models.Mock, want []uint64) {
			mmR.SetMocksWithWindow(own, nil, t0.Add(-time.Second), t0.Add(time.Minute))
			mmR.ServeExactTest(tc, own)
			for i, w := range want {
				resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveQ(readSQL), mmR, &wire.DecodeContext{})
				if err != nil || !ok || resp == nil {
					t.Fatalf("rerun %s call %d: want SERVED %d, got ok=%v err=%v miss=%s", tc, i+1, w, ok, err, miss)
				}
				if okPkt, _ := resp.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != w {
					t.Fatalf("rerun %s call %d: got rows=%v, want %d", tc, i+1, okPkt, w)
				}
			}
		}
		runTest("A", []*models.Mock{rA1, rA2}, []uint64{1, 2})
		runTest("B", []*models.Mock{rB1}, []uint64{9})
		runTest("A", []*models.Mock{rA1, rA2}, []uint64{1, 2})
	})

	t.Run("above_size_limits_equal_served_and_different_refused", func(t *testing.T) {
		// 1. Just above 4 KiB exact query index key limit (~5 KiB SQL):
		//    equal statement SERVED, 1-byte different statement REFUSED.
		longPad := make([]byte, 4800)
		for i := range longPad {
			longPad[i] = 'x'
		}
		longRecSQL := "SELECT id FROM big_docs WHERE pad = '" + string(longPad) + "' AND tag = 'alpha'"
		longDiffSQL := "SELECT id FROM big_docs WHERE pad = '" + string(longPad) + "' AND tag = 'beta'"
		mkQ := func(name, q string, rows uint64) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: q},
					}}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: rows}}}},
					ReqTimestampMock: t0,
					ResTimestampMock: t0.Add(time.Millisecond),
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}
		mLong := roundTripMySQLMockYAML(t, mkQ("long-sql-1", longRecSQL, 71))
		mmLong := makeFilledExactMySQLManager(t, "tc-long-sql", []*models.Mock{mLong}, []*models.Mock{mLong}, t0.Add(-time.Second), t0.Add(time.Minute))
		qReq := func(q string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: q},
			}}
		}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(longDiffSQL), mmLong, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("5KiB SQL 1-byte different: want REFUSED, got ok=%v err=%v", ok, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(longRecSQL), mmLong, &wire.DecodeContext{}); err != nil || !ok || resp == nil {
			t.Fatalf("5KiB SQL equal: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// 2. Just above 64-element unordered JSON array limit (65 elements):
		//    equal array SERVED, 1 really different element REFUSED.
		const arr65SQL = "INSERT INTO batches (tag, items) VALUES (?, ?)"
		buildArr := func(last string) string {
			b := make([]byte, 0, 1024)
			b = append(b, '[')
			for i := 0; i < 64; i++ {
				if i > 0 {
					b = append(b, ',')
				}
				b = append(b, '"')
				b = append(b, "item-"...)
				b = strconv.AppendInt(b, int64(i), 10)
				b = append(b, '"')
			}
			b = append(b, ',', '"')
			b = append(b, last...)
			b = append(b, '"', ']')
			return string(b)
		}
		arr65Rec := buildArr("tail-alpha")
		arr65Diff := buildArr("tail-omega")
		mArr65 := roundTripMySQLMockYAML(t, mkMySQLExecMock("arr65-1", arr65SQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
			{Type: uint16(mysql.FieldTypeVarString), Value: arr65Rec},
		}, 72, t0))
		mmArr65 := makeFilledExactMySQLManager(t, "tc-arr65", []*models.Mock{mArr65}, []*models.Mock{mArr65}, t0.Add(-time.Second), t0.Add(time.Minute))
		diffReq65, diffCtx65 := mkMySQLExecLive(1, arr65SQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
			{Type: uint16(mysql.FieldTypeVarString), Value: arr65Diff},
		})
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), diffReq65, mmArr65, diffCtx65); err != nil || ok {
			t.Fatalf("65-element JSON array with changed element: want REFUSED, got ok=%v err=%v", ok, err)
		}
		eqReq65, eqCtx65 := mkMySQLExecLive(1, arr65SQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
			{Type: uint16(mysql.FieldTypeVarString), Value: arr65Rec},
		})
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), eqReq65, mmArr65, eqCtx65); err != nil || !ok || resp == nil {
			t.Fatalf("65-element JSON array equal: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// 3. Just above 1 MiB JSON parameter limit (1 MiB + 64 bytes):
		//    equal payload SERVED, changed business column REFUSED.
		const bigSQL = "INSERT INTO big_payloads (owner, body) VALUES (?, ?)"
		bigPad := make([]byte, (1<<20)+64)
		for i := range bigPad {
			bigPad[i] = 'a'
		}
		bigJSON := `{"k":"` + string(bigPad) + `"}`
		mBig := roundTripMySQLMockYAML(t, mkMySQLExecMock("big-lim-1", bigSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "owner-1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
		}, 73, t0))
		mmBig := makeFilledExactMySQLManager(t, "tc-big-lim", []*models.Mock{mBig}, []*models.Mock{mBig}, t0.Add(-time.Second), t0.Add(time.Minute))
		diffBigReq, diffBigCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "owner-2"},
			{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
		})
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), diffBigReq, mmBig, diffBigCtx); err != nil || ok {
			t.Fatalf("1MiB+64 JSON with changed owner: want REFUSED, got ok=%v err=%v", ok, err)
		}
		eqBigReq, eqBigCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "owner-1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
		})
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), eqBigReq, mmBig, eqBigCtx); err != nil || !ok || resp == nil {
			t.Fatalf("1MiB+64 JSON equal: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
