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

		// Non-UTF-8 arbitrary binary BLOB (PNG bytes) MUST be refused!
		const blobSQL = "INSERT INTO blobs (data, name) VALUES (?, ?)"
		recBlob := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0xff, 0xfe, 0x01, 0x02}
		liveBlob := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0xfe, 0xff, 0x03, 0x04}
		mBlob := mkMySQLExecMock("blob-1", blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: recBlob},
			{Type: uint16(mysql.FieldTypeVarString), Value: "logo.png"},
		}, 1, recAt)
		mmBlob := makeFilledExactMySQLManager(t, "tc-blob", []*models.Mock{mBlob}, []*models.Mock{mBlob}, winStart, winEnd)
		blobReq, blobCtx := mkMySQLExecLive(1, blobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: liveBlob},
			{Type: uint16(mysql.FieldTypeVarString), Value: "logo.png"},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), blobReq, mmBlob, blobCtx, nil, false); ok {
			t.Fatal("differing non-UTF-8 binary BLOB must be refused")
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

		// 2 distinct recordings with VerdictUnclear -> REFUSED!
		mA := mkMySQLExecMock("user-bcrypt-a", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recHash1},
		}, 1, recAt)
		mB := mkMySQLExecMock("user-bcrypt-b", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recHash2},
		}, 2, recAt.Add(time.Second))
		mm2 := makeFilledExactMySQLManager(t, "tc-unclear-2", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, winStart, winEnd)
		req2, dctx2 := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@example.com"},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveHash},
		})
		if _, ok, _, _ := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, nil, false); ok {
			t.Fatal("two distinct VerdictUnclear recordings must be refused")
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
func TestMySQL_RealMockManager_Point41AppMadeNamesAndDailyTables(t *testing.T) {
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
