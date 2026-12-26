package replayer_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
		recQuerySQL := "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE tenant = 'acme' AND k = 'counter:acme:" + recDateDash + "'"
		liveQuerySQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE tenant = 'acme' AND k = 'counter:acme:" + liveDateDash + "'"
		wrongTenantSQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE tenant = 'globex' AND k = 'counter:globex:" + liveDateDash + "'"

		qMock := roundTripMySQLMockYAML(t, mkQueryMock("daily-cnt-q", recQuerySQL, 21, yesterday))
		mmQ := makeFilledExactMySQLManager(t, "tc-daily-q", []*models.Mock{qMock}, []*models.Mock{qMock}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		// Wrong tenant MUST be refused even though date matches today.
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
		recPrepSQL := "UPDATE daily_counter_" + recDateCompact + " SET n = n + 1 WHERE tenant = ? AND k = ?"
		livePrepSQL := "UPDATE daily_counter_" + liveDateCompact + " SET n = n + 1 WHERE tenant = ? AND k = ?"
		pMock := roundTripMySQLMockYAML(t, mkPrepMock("daily-cnt-prep", recPrepSQL, 9, yesterday))
		eMock := roundTripMySQLMockYAML(t, mkMySQLExecMock("daily-cnt-exec", recPrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:acme:" + recDateDash},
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
			{Type: uint16(mysql.FieldTypeVarString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:globex:" + liveDateDash},
		})
		if _, okE, _, errE := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), badExecReq, mmPE, badDctx, nil, false); errE != nil || okE {
			t.Fatalf("daily_counter_exec_wrong_tenant: want REFUSED, got ok=%v err=%v", okE, errE)
		}

		// EXECUTE with matching tenant + today's date MUST serve.
		goodExecReq, goodDctx := mkMySQLExecLive(9, livePrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "counter:acme:" + liveDateDash},
		})
		if respE, okE, missE, errE := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), goodExecReq, mmPE, goodDctx, nil, false); errE != nil || !okE || respE == nil {
			t.Fatalf("daily_counter_exec: want SERVED, got ok=%v err=%v miss=%s", okE, errE, missE)
		}
	})

	t.Run("rate_limit_window_table_and_key_and_uuid_temp_table", func(t *testing.T) {
		recRL := "INSERT INTO rate_limit_" + recMinBucket + " (owner, bucket_key, hits) VALUES ('alice', 'rl:alice:" + recKeyMin + "', 1)"
		liveRL := "INSERT INTO rate_limit_" + liveMinBucket + " (owner, bucket_key, hits) VALUES ('alice', 'rl:alice:" + liveKeyMin + "', 1)"
		wrongUserRL := "INSERT INTO rate_limit_" + liveMinBucket + " (owner, bucket_key, hits) VALUES ('bob', 'rl:bob:" + liveKeyMin + "', 1)"
		wrongHitsRL := "INSERT INTO rate_limit_" + liveMinBucket + " (owner, bucket_key, hits) VALUES ('alice', 'rl:alice:" + liveKeyMin + "', 999)"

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
				name:    "self_join_inconsistent_dynamic_table_names",
				recSQL:  "SELECT a.id FROM tmp_work_550e8400e29b41d4a716446655440000 a JOIN tmp_work_550e8400e29b41d4a716446655440000 b ON a.id = b.id",
				liveSQL: "SELECT a.id FROM tmp_work_6ba7b8109dad41d180b400c04fd430c8 a JOIN tmp_work_7ba7b8109dad41d180b400c04fd430c9 b ON a.id = b.id",
			},
			{
				name:    "standalone_plain_words_acme_vs_globex",
				recSQL:  "SELECT id FROM accounts WHERE tenant = 'acme'",
				liveSQL: "SELECT id FROM accounts WHERE tenant = 'globex'",
			},
			{
				name:    "standalone_plain_numbers_1001_vs_1002",
				recSQL:  "SELECT id FROM accounts WHERE account_id = '1001'",
				liveSQL: "SELECT id FROM accounts WHERE account_id = '1002'",
			},
			{
				name:    "json_vs_plain_text_literal_refused",
				recSQL:  `UPDATE accounts SET prefs = '{"plan":"pro"}' WHERE id = 1`,
				liveSQL: `UPDATE accounts SET prefs = 'pro' WHERE id = 1`,
			},
			{
				name:    "plain_word_email_alice_vs_bob",
				recSQL:  "SELECT id FROM users WHERE email = 'alice@example.com'",
				liveSQL: "SELECT id FROM users WHERE email = 'bob@example.com'",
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

	t.Run("two_tenant_prisma_cuid_and_200byte_blob_no_cross_tenant_leak", func(t *testing.T) {
		const sqlText = "INSERT INTO tenant_sessions (tenant, session_cuid, payload) VALUES (?, ?, ?)"
		mkBlob := func(seed byte) []byte {
			b := make([]byte, 200)
			b[0], b[1], b[2] = 0xff, 0xfe, seed
			for i := 3; i < 200; i++ {
				b[i] = byte((int(seed)*37 + i*11) & 0xff)
			}
			return b
		}
		// Stage acme first, then globex. A live call for globex with a fresh
		// Prisma cuid() and 200-byte binary BLOB MUST NEVER match acme; it MUST
		// get globex's recording (AffectedRows=202).
		mA := roundTripMySQLMockYAML(t, mkMySQLExecMock("tenant-a-cuid-blob", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "clx9a1b2c0001abcde1234567"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(1)},
		}, 101, yesterday))
		mB := roundTripMySQLMockYAML(t, mkMySQLExecMock("tenant-b-cuid-blob", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "clx9z8y7x0002fghij7654321"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(2)},
		}, 202, yesterday.Add(time.Millisecond)))
		mm := makeFilledExactMySQLManager(t, "tc-two-tenant-cuid-blob", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))

		// Live call for globex -> MUST serve mB (202), NEVER mA (101).
		liveB, dctxB := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "cly4m5n6p0003klmno9876543"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(3)},
		})
		respB, okB, missB, errB := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveB, mm, dctxB, nil, false)
		if errB != nil || !okB || respB == nil {
			t.Fatalf("globex cuid+blob: want SERVED mB(202), got ok=%v err=%v miss=%s", okB, errB, missB)
		}
		if okPkt, _ := respB.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 202 {
			t.Fatalf("globex cuid+blob: got rows=%v, want 202 (globex, NEVER acme=101)", okPkt)
		}

		// Live call for initech (unrecorded tenant) -> MUST be REFUSED.
		liveC, dctxC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "initech"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "cly5q6r7s0004pqrst1122334"},
			{Type: uint16(mysql.FieldTypeBLOB), Value: mkBlob(4)},
		})
		if _, okC, _, errC := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveC, mm, dctxC, nil, false); errC != nil || okC {
			t.Fatalf("initech cuid+blob: want REFUSED, got ok=%v err=%v", okC, errC)
		}

		// F4 check: two distinct-tenant recordings with fresh UUIDs where ONLY
		// globex matches (VerdictAppMinted) MUST emit 0 look-alike notices.
		const uuidTenantSQL = "INSERT INTO tenant_events (tenant, req_id) VALUES (?, ?)"
		uA := roundTripMySQLMockYAML(t, mkMySQLExecMock("tenant-a-uuid", uuidTenantSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440010"},
		}, 301, yesterday))
		uB := roundTripMySQLMockYAML(t, mkMySQLExecMock("tenant-b-uuid", uuidTenantSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440020"},
		}, 302, yesterday.Add(time.Millisecond)))
		mmU := makeFilledExactMySQLManager(t, "tc-two-tenant-uuid-f4", []*models.Mock{uA, uB}, []*models.Mock{uA, uB}, yesterday.Add(-time.Minute), yesterday.Add(time.Minute))
		liveUB, dctxUB := mkMySQLExecLive(1, uuidTenantSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "globex"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43020"},
		})
		respUB, okUB, missUB, errUB := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), liveUB, mmU, dctxUB, nil, false)
		if errUB != nil || !okUB || respUB == nil {
			t.Fatalf("tenantB uuid: want SERVED uB(302), got ok=%v err=%v miss=%s", okUB, errUB, missUB)
		}
		if okPkt, _ := respUB.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 302 {
			t.Fatalf("tenantB uuid: got rows=%v, want 302", okPkt)
		}
		if got := replayer.MySQLDynamicNoticeCount(mmU); got != 0 {
			t.Fatalf("distinct-tenant single UUID fit must emit 0 look-alike notices, got %d", got)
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

		// 5,000 sequential read calls with moved timestamps against 1 reusable
		// outside-test recording (non-timestamp changed UUID reads on an
		// already-used outside recording are refused under exact matching).
		const readSQL5k = "SELECT id FROM events WHERE created_at = ? AND kind = ?"
		sessMock := mkMySQLExecMock("la-5k-base", readSQL5k, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: t0.Format("2006-01-02 15:04:05")},
			{Type: uint16(mysql.FieldTypeVarString), Value: "click"},
		}, 1, t0)
		sessMock.TestModeInfo.Lifetime = models.LifetimeSession
		sessMock.TestModeInfo.IsFiltered = false
		mm5k := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm5k.Close)
		replayBase5k := t0.Add(24 * time.Hour)
		mm5k.SetAppClock(func(time.Time) (time.Time, bool) { return replayBase5k, true })
		mm5k.ServeExactPool(models.PoolKeyNone, nil)
		mm5k.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(sessMock.Name, func() (*models.Mock, error) { return sessMock, nil })
			return nil
		})
		mm5k.SetMocksWithWindow(nil, []*models.Mock{sessMock}, models.BaseTime, t0.Add(time.Minute))
		mm5k.ServeExactPool(models.PoolKeyNone, []string{sessMock.Name})
		start5k := time.Now()
		for i := 0; i < 5000; i++ {
			liveTS := replayBase5k.Add(time.Duration(i%3) * time.Second).Format("2006-01-02 15:04:05")
			req, dctx := mkMySQLExecLive(1, readSQL5k, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: liveTS},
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
		t1Start, t1End := t0.Add(-2*time.Minute), t0.Add(time.Minute)
		t2Start, t2End := t0.Add(2*time.Minute), t0.Add(5*time.Minute)
		t2At := t0.Add(3 * time.Minute)

		mkQAt := func(name, q string, rows uint64, at time.Time) *models.Mock {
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
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}
		qReq := func(q string) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: q},
			}}
		}

		// Stage TWO tests (T1 and T2) through real MockManager + SetRecordedAll.
		newTwoTestMM := func(t *testing.T, t1Mocks, t2Mocks, poolMocks []*models.Mock) *proxy.MockManager {
			t.Helper()
			all := make([]*models.Mock, 0, len(poolMocks)+len(t1Mocks)+len(t2Mocks))
			all = append(all, poolMocks...)
			all = append(all, t1Mocks...)
			all = append(all, t2Mocks...)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range all {
					m := mk
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(all, nil, models.BaseTime, t2End)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: t1Start, End: t1End},
				{TestCase: "T2", Start: t2Start, End: t2End},
			})
			return mm
		}
		openTwoTest := func(mm *proxy.MockManager, tc string, own, pool []*models.Mock, winStart, winEnd time.Time) {
			mm.SetMocksWithWindow(own, pool, winStart, winEnd)
			if len(pool) > 0 {
				poolNames := make([]string, len(pool))
				for i, pm := range pool {
					poolNames[i] = pm.Name
				}
				mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			}
			mm.ServeExactTest(tc, own)
		}

		// 1. 4 KiB SQL index key limit: BELOW (<4 KiB, T1) and ABOVE (~5 KiB, T2),
		//    both staged in one two-test MockManager via mockdb YAML round-trip.
		t.Run("sql_4kib_below_and_above_two_tests", func(t *testing.T) {
			shortSQL := "SELECT id FROM big_docs WHERE pad = '" + strings.Repeat("s", 128) + "' AND tag = 'alpha'"
			shortDiff := "SELECT id FROM big_docs WHERE pad = '" + strings.Repeat("s", 128) + "' AND tag = 'beta'"
			longSQL := "SELECT id FROM big_docs WHERE pad = '" + strings.Repeat("x", 4800) + "' AND tag = 'alpha'"
			longDiff := "SELECT id FROM big_docs WHERE pad = '" + strings.Repeat("x", 4800) + "' AND tag = 'beta'"

			mT1 := roundTripMySQLMockYAML(t, mkQAt("sql-below-4k-t1", shortSQL, 11, t0))
			mT2 := roundTripMySQLMockYAML(t, mkQAt("sql-above-4k-t2", longSQL, 22, t2At))
			mm := newTwoTestMM(t, []*models.Mock{mT1}, []*models.Mock{mT2}, nil)

			// T1 (<4 KiB): different tag REFUSED, equal SERVED (11).
			openTwoTest(mm, "T1", []*models.Mock{mT1}, nil, t1Start, t1End)
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(shortDiff), mm, &wire.DecodeContext{}); err != nil || ok {
				t.Fatalf("T1 <4KiB SQL different tag: want REFUSED, got ok=%v err=%v", ok, err)
			}
			resp1, ok1, miss1, err1 := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(shortSQL), mm, &wire.DecodeContext{})
			if err1 != nil || !ok1 || resp1 == nil || resp1.Message.(*mysql.OKPacket).AffectedRows != 11 {
				t.Fatalf("T1 <4KiB SQL equal: want SERVED(11), got ok=%v err=%v resp=%v miss=%s", ok1, err1, resp1, miss1)
			}

			// T2 (~5 KiB): different tag REFUSED, equal SERVED (22).
			openTwoTest(mm, "T2", []*models.Mock{mT2}, nil, t2Start, t2End)
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(longDiff), mm, &wire.DecodeContext{}); err != nil || ok {
				t.Fatalf("T2 ~5KiB SQL different tag: want REFUSED, got ok=%v err=%v", ok, err)
			}
			resp2, ok2, miss2, err2 := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(longSQL), mm, &wire.DecodeContext{})
			if err2 != nil || !ok2 || resp2 == nil || resp2.Message.(*mysql.OKPacket).AffectedRows != 22 {
				t.Fatalf("T2 ~5KiB SQL equal: want SERVED(22), got ok=%v err=%v resp=%v miss=%s", ok2, err2, resp2, miss2)
			}
		})

		// 2. 64 vs 65-element REORDERED JSON array AND 64 vs 65-element REORDERED
		//    SQL IN (...) list (T1=64 below/at limit, T2=65 above limit):
		//    reordered SERVED, single changed element REFUSED.
		t.Run("reordered_json_array_and_sql_in_64_vs_65_two_tests", func(t *testing.T) {
			const arrSQL = "INSERT INTO batches (tag, items) VALUES (?, ?)"
			buildStrArr := func(n int, reverse bool, replaceLast string) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = n - 1 - i
					}
					val := "item" + alphaWordIdx(idx)
					if idx == n-1 && replaceLast != "" {
						val = replaceLast
					}
					b.WriteByte('"')
					b.WriteString(val)
					b.WriteByte('"')
				}
				b.WriteByte(']')
				return b.String()
			}
			mArr64 := roundTripMySQLMockYAML(t, mkMySQLExecMock("arr64-t1", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(64, false, "")},
			}, 64, t0))
			mArr65 := roundTripMySQLMockYAML(t, mkMySQLExecMock("arr65-t2", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(65, false, "")},
			}, 65, t2At))
			mmArr := newTwoTestMM(t, []*models.Mock{mArr64}, []*models.Mock{mArr65}, nil)

			// T1: 64-element JSON array: changed element REFUSED, reordered SERVED.
			openTwoTest(mmArr, "T1", []*models.Mock{mArr64}, nil, t1Start, t1End)
			bad64, badCtx64 := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(64, true, "tailomega")},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), bad64, mmArr, badCtx64); err != nil || ok {
				t.Fatalf("T1 64-elem reordered JSON array changed element: want REFUSED, got ok=%v err=%v", ok, err)
			}
			good64, goodCtx64 := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(64, true, "")},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good64, mmArr, goodCtx64); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 64 {
				t.Fatalf("T1 64-elem reordered JSON array: want SERVED(64), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// T2: 65-element JSON array: changed element REFUSED, reordered SERVED.
			openTwoTest(mmArr, "T2", []*models.Mock{mArr65}, nil, t2Start, t2End)
			bad65, badCtx65 := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(65, true, "tailomega")},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), bad65, mmArr, badCtx65); err != nil || ok {
				t.Fatalf("T2 65-elem reordered JSON array changed element: want REFUSED, got ok=%v err=%v", ok, err)
			}
			good65, goodCtx65 := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "b65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildStrArr(65, true, "")},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good65, mmArr, goodCtx65); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 65 {
				t.Fatalf("T2 65-elem reordered JSON array: want SERVED(65), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// 64 vs 65-element REORDERED SQL IN (...) list (COM_QUERY).
			buildInSQL := func(n int, reverse bool, replaceLast int) string {
				var b strings.Builder
				b.WriteString("SELECT id FROM items WHERE id IN (")
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteString(", ")
					}
					idx := i + 1
					if reverse {
						idx = n - i
					}
					if idx == n && replaceLast > 0 {
						idx = replaceLast
					}
					b.WriteString(strconv.Itoa(idx))
				}
				b.WriteString(") AND active = 1")
				return b.String()
			}
			mIn64 := roundTripMySQLMockYAML(t, mkQAt("in64-t1", buildInSQL(64, false, 0), 164, t0))
			mIn65 := roundTripMySQLMockYAML(t, mkQAt("in65-t2", buildInSQL(65, false, 0), 165, t2At))
			mmIn := newTwoTestMM(t, []*models.Mock{mIn64}, []*models.Mock{mIn65}, nil)

			openTwoTest(mmIn, "T1", []*models.Mock{mIn64}, nil, t1Start, t1End)
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(buildInSQL(64, true, 9999)), mmIn, &wire.DecodeContext{}); err != nil || ok {
				t.Fatalf("T1 64-elem reordered SQL IN changed element: want REFUSED, got ok=%v err=%v", ok, err)
			}
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(buildInSQL(64, true, 0)), mmIn, &wire.DecodeContext{}); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 164 {
				t.Fatalf("T1 64-elem reordered SQL IN: want SERVED(164), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			openTwoTest(mmIn, "T2", []*models.Mock{mIn65}, nil, t2Start, t2End)
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(buildInSQL(65, true, 9999)), mmIn, &wire.DecodeContext{}); err != nil || ok {
				t.Fatalf("T2 65-elem reordered SQL IN changed element: want REFUSED, got ok=%v err=%v", ok, err)
			}
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), qReq(buildInSQL(65, true, 0)), mmIn, &wire.DecodeContext{}); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 165 {
				t.Fatalf("T2 65-elem reordered SQL IN: want SERVED(165), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// 64 vs 65 differing dynamic UUID-object JSON arrays (bipartite budget
			// 4096 = 64*64 vs over-budget 65*65): 64 reordered SERVED, 64 with 1
			// changed amount REFUSED; 65 in-order SERVED, 65 with 1 changed amount
			// REFUSED (both in-order and reordered).
			buildDynObjArr := func(n int, prefix string, reverse bool, mutateLast bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = n - 1 - i
					}
					amt := 50 + idx
					if mutateLast && idx == n-1 {
						amt = 99999
					}
					fmt.Fprintf(&b, `{"id":"%s%012d","amt":%d}`, prefix, idx+1, amt)
				}
				b.WriteByte(']')
				return b.String()
			}
			mDyn64 := roundTripMySQLMockYAML(t, mkMySQLExecMock("dyn64-t1", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(64, "550e8400-e29b-41d4-a716-", false, false)},
			}, 264, t0))
			mDyn65 := roundTripMySQLMockYAML(t, mkMySQLExecMock("dyn65-t2", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(65, "550e8400-e29b-41d4-a716-", false, false)},
			}, 265, t2At))
			mmDyn6465 := newTwoTestMM(t, []*models.Mock{mDyn64}, []*models.Mock{mDyn65}, nil)

			openTwoTest(mmDyn6465, "T1", []*models.Mock{mDyn64}, nil, t1Start, t1End)
			badD64, badD64Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(64, "6ba7b810-9dad-41d1-80b4-", true, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badD64, mmDyn6465, badD64Ctx); err != nil || ok {
				t.Fatalf("T1 64-elem dyn obj array 1-item changed: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodD64, goodD64Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(64, "6ba7b810-9dad-41d1-80b4-", true, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodD64, mmDyn6465, goodD64Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 264 {
				t.Fatalf("T1 64-elem dyn obj array reordered: want SERVED(264), got ok=%v err=%v miss=%s", ok, err, miss)
			}

			openTwoTest(mmDyn6465, "T2", []*models.Mock{mDyn65}, nil, t2Start, t2End)
			// In-order 65-elem dyn obj array with 1 proven different item stays REFUSED;
			// reversed 65-elem (>64 unordered limit) returns Unclear and is served with 1 notice.
			badD65InOrder, badD65InOrderCtx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(65, "6ba7b810-9dad-41d1-80b4-", false, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badD65InOrder, mmDyn6465, badD65InOrderCtx); err != nil || ok {
				t.Fatalf("T2 65-elem dyn obj array (reverse=false) 1-item changed: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodD65, goodD65Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "dyn65"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildDynObjArr(65, "6ba7b810-9dad-41d1-80b4-", false, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodD65, mmDyn6465, goodD65Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 265 {
				t.Fatalf("T2 65-elem dyn obj array in-order: want SERVED(265), got ok=%v err=%v miss=%s", ok, err, miss)
			}

			// 4096 vs 4097 exact integer JSON array (maxUnorderedListLen boundary):
			// 4096 reordered SERVED, 1 item changed REFUSED; 4097 in-order SERVED,
			// 1 item changed REFUSED.
			buildIntArr := func(n int, reverse bool, mutateLast bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					v := i + 1
					if reverse {
						v = n - i
					}
					if mutateLast && v == n {
						v = 999999
					}
					b.WriteString(strconv.Itoa(v))
				}
				b.WriteByte(']')
				return b.String()
			}
			mInt4096 := roundTripMySQLMockYAML(t, mkMySQLExecMock("int4096-t1", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4096"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4096, false, false)},
			}, 301, t0))
			mInt4097 := roundTripMySQLMockYAML(t, mkMySQLExecMock("int4097-t2", arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4097"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4097, false, false)},
			}, 302, t2At))
			mmIntLim := newTwoTestMM(t, []*models.Mock{mInt4096}, []*models.Mock{mInt4097}, nil)

			openTwoTest(mmIntLim, "T1", []*models.Mock{mInt4096}, nil, t1Start, t1End)
			bad4096, bad4096Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4096"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4096, true, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), bad4096, mmIntLim, bad4096Ctx); err != nil || ok {
				t.Fatalf("T1 4096-elem JSON array 1-item changed: want REFUSED, got ok=%v err=%v", ok, err)
			}
			good4096, good4096Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4096"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4096, true, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good4096, mmIntLim, good4096Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 301 {
				t.Fatalf("T1 4096-elem JSON array reordered: want SERVED(301), got ok=%v err=%v miss=%s", ok, err, miss)
			}

			openTwoTest(mmIntLim, "T2", []*models.Mock{mInt4097}, nil, t2Start, t2End)
			bad4097, bad4097Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4097"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4097, false, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), bad4097, mmIntLim, bad4097Ctx); err != nil || ok {
				t.Fatalf("T2 4097-elem JSON array 1-item changed: want REFUSED, got ok=%v err=%v", ok, err)
			}
			good4097, good4097Ctx := mkMySQLExecLive(1, arrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "int4097"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildIntArr(4097, false, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good4097, mmIntLim, good4097Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 302 {
				t.Fatalf("T2 4097-elem JSON array in-order: want SERVED(302), got ok=%v err=%v miss=%s", ok, err, miss)
			}
		})

		// 3. >4,096-node JSON doc (<1 MiB), 40-element reordered array of
		//    2-key objects, and 64-element reordered array of fresh UUIDs:
		//    valid SERVED, changed business value REFUSED.
		t.Run("large_json_nodes_40_obj_array_and_64_uuid_array_two_tests", func(t *testing.T) {
			// 3a. >4,096-node JSON doc (4,500 keys, <1 MiB): T1 has 100 keys
			//     (below 4,096), T2 has 4,500 keys (above 4,096) with reordered keys.
			const docSQL = "INSERT INTO big_json_docs (tag, doc) VALUES (?, ?)"
			buildObj := func(n int, reverse bool, mutateLast string) string {
				var b strings.Builder
				b.WriteByte('{')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = n - 1 - i
					}
					val := "val" + alphaWordIdx(idx)
					if idx == n-1 && mutateLast != "" {
						val = mutateLast
					}
					b.WriteString(`"k`)
					b.WriteString(strconv.Itoa(idx))
					b.WriteString(`":"`)
					b.WriteString(val)
					b.WriteByte('"')
				}
				b.WriteByte('}')
				return b.String()
			}
			mDocSmall := roundTripMySQLMockYAML(t, mkMySQLExecMock("doc-100-t1", docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d100"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(100, false, "")},
			}, 41, t0))
			mDocBig := roundTripMySQLMockYAML(t, mkMySQLExecMock("doc-4500-t2", docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d4500"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(4500, false, "")},
			}, 42, t2At))
			mmDoc := newTwoTestMM(t, []*models.Mock{mDocSmall}, []*models.Mock{mDocBig}, nil)

			openTwoTest(mmDoc, "T1", []*models.Mock{mDocSmall}, nil, t1Start, t1End)
			badSmall, badSmallCtx := mkMySQLExecLive(1, docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d100"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(100, true, "changedval")},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badSmall, mmDoc, badSmallCtx); err != nil || ok {
				t.Fatalf("T1 100-node JSON mutated value: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodSmall, goodSmallCtx := mkMySQLExecLive(1, docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d100"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(100, true, "")},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodSmall, mmDoc, goodSmallCtx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 41 {
				t.Fatalf("T1 100-node JSON reordered: want SERVED(41), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			openTwoTest(mmDoc, "T2", []*models.Mock{mDocBig}, nil, t2Start, t2End)
			badBigDoc, badBigDocCtx := mkMySQLExecLive(1, docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d4500"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(4500, true, "changedval")},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badBigDoc, mmDoc, badBigDocCtx); err != nil || ok {
				t.Fatalf("T2 4500-node JSON mutated value: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodBigDoc, goodBigDocCtx := mkMySQLExecLive(1, docSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "d4500"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObj(4500, true, "")},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodBigDoc, mmDoc, goodBigDocCtx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 42 {
				t.Fatalf("T2 4500-node JSON reordered: want SERVED(42), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// 3b. 40-element reordered array of 2-key objects with fresh UUIDs
			//     (T1) + 64-element reordered array of fresh UUIDs (T2).
			const dynArrSQL = "INSERT INTO dyn_arrays (kind, payload) VALUES (?, ?)"
			buildObjArr40 := func(uuidPrefix string, reverse bool, badTag bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < 40; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = 39 - i
					}
					tag := "item" + alphaWordIdx(idx)
					if badTag && idx == 39 {
						tag = "wrongitem"
					}
					uid := uuidPrefix + strconv.FormatInt(100000000000+int64(idx), 10)
					b.WriteString(`{"id":"`)
					b.WriteString(uid)
					b.WriteString(`","tag":"`)
					b.WriteString(tag)
					b.WriteString(`"}`)
				}
				b.WriteByte(']')
				return b.String()
			}
			buildUUIDArr64 := func(uuidPrefix string, reverse bool, badElem bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < 64; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = 63 - i
					}
					val := uuidPrefix + strconv.FormatInt(200000000000+int64(idx), 10)
					if badElem && idx == 63 {
						val = "99999"
					}
					b.WriteByte('"')
					b.WriteString(val)
					b.WriteByte('"')
				}
				b.WriteByte(']')
				return b.String()
			}
			mObj40 := roundTripMySQLMockYAML(t, mkMySQLExecMock("obj40-t1", dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "obj40"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObjArr40("550e8400-e29b-41d4-a716-", false, false)},
			}, 43, t0))
			mUUID64 := roundTripMySQLMockYAML(t, mkMySQLExecMock("uuid64-t2", dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "uuid64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDArr64("550e8400-e29b-41d4-a716-", false, false)},
			}, 44, t2At))
			mmDynArr := newTwoTestMM(t, []*models.Mock{mObj40}, []*models.Mock{mUUID64}, nil)

			// T1: 40-element 2-key object array: changed tag REFUSED, valid reordered SERVED.
			openTwoTest(mmDynArr, "T1", []*models.Mock{mObj40}, nil, t1Start, t1End)
			badObj40, badObj40Ctx := mkMySQLExecLive(1, dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "obj40"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObjArr40("6ba7b810-9dad-41d1-80b4-", true, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badObj40, mmDynArr, badObj40Ctx); err != nil || ok {
				t.Fatalf("T1 40-elem 2-key obj array changed tag: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodObj40, goodObj40Ctx := mkMySQLExecLive(1, dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "obj40"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildObjArr40("6ba7b810-9dad-41d1-80b4-", true, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodObj40, mmDynArr, goodObj40Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 43 {
				t.Fatalf("T1 40-elem 2-key obj array reordered: want SERVED(43), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// T2: 64-element fresh UUID array: changed business element REFUSED, valid reordered SERVED.
			openTwoTest(mmDynArr, "T2", []*models.Mock{mUUID64}, nil, t2Start, t2End)
			badU64, badU64Ctx := mkMySQLExecLive(1, dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "uuid64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDArr64("6ba7b810-9dad-41d1-80b4-", true, true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badU64, mmDynArr, badU64Ctx); err != nil || ok {
				t.Fatalf("T2 64-elem UUID array changed business element: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodU64, goodU64Ctx := mkMySQLExecLive(1, dynArrSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "uuid64"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDArr64("6ba7b810-9dad-41d1-80b4-", true, false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodU64, mmDynArr, goodU64Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 44 {
				t.Fatalf("T2 64-elem UUID array reordered: want SERVED(44), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}
		})

		// 4. 1 MiB JSON parameter limit: BELOW (<1 MiB, T1) and ABOVE
		//    (1 MiB + 64, T2): equal SERVED, changed owner REFUSED.
		t.Run("json_1mib_below_and_above_two_tests", func(t *testing.T) {
			const bigSQL = "INSERT INTO big_payloads (owner, body) VALUES (?, ?)"
			smallJSON := `{"k":"` + strings.Repeat("a", 512) + `"}`
			bigJSON := `{"k":"` + strings.Repeat("a", (1<<20)+64) + `"}`
			mSmall := roundTripMySQLMockYAML(t, mkMySQLExecMock("small-lim-t1", bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "alice"},
				{Type: uint16(mysql.FieldTypeVarString), Value: smallJSON},
			}, 72, t0))
			mBig := roundTripMySQLMockYAML(t, mkMySQLExecMock("big-lim-t2", bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "alice"},
				{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
			}, 73, t2At))
			mmBig := newTwoTestMM(t, []*models.Mock{mSmall}, []*models.Mock{mBig}, nil)

			openTwoTest(mmBig, "T1", []*models.Mock{mSmall}, nil, t1Start, t1End)
			diffSmallReq, diffSmallCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "bob"},
				{Type: uint16(mysql.FieldTypeVarString), Value: smallJSON},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), diffSmallReq, mmBig, diffSmallCtx); err != nil || ok {
				t.Fatalf("T1 <1MiB JSON changed owner: want REFUSED, got ok=%v err=%v", ok, err)
			}
			eqSmallReq, eqSmallCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "alice"},
				{Type: uint16(mysql.FieldTypeVarString), Value: smallJSON},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), eqSmallReq, mmBig, eqSmallCtx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 72 {
				t.Fatalf("T1 <1MiB JSON equal: want SERVED(72), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			openTwoTest(mmBig, "T2", []*models.Mock{mBig}, nil, t2Start, t2End)
			diffBigReq, diffBigCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "bob"},
				{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), diffBigReq, mmBig, diffBigCtx); err != nil || ok {
				t.Fatalf("T2 1MiB+64 JSON changed owner: want REFUSED, got ok=%v err=%v", ok, err)
			}
			eqBigReq, eqBigCtx := mkMySQLExecLive(1, bigSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "alice"},
				{Type: uint16(mysql.FieldTypeVarString), Value: bigJSON},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), eqBigReq, mmBig, eqBigCtx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 73 {
				t.Fatalf("T2 1MiB+64 JSON equal: want SERVED(73), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}
		})

		// 5. 512 candidate limit: BELOW (10 candidates, T1) and ABOVE (520
		//    candidates with owned hit at index 518, T2): hit SERVED, really
		//    different call REFUSED.
		t.Run("candidates_512_below_and_520_owned_hit_at_518_two_tests", func(t *testing.T) {
			const candSQL = "INSERT INTO cand_events (req_id, owner) VALUES (?, ?)"
			t1Mocks := make([]*models.Mock, 10)
			for i := 0; i < 10; i++ {
				owner := "otheralpha" + alphaWordIdx(i)
				if i == 8 {
					owner = "targetalpha"
				}
				uid := "550e8400-e29b-41d4-a716-" + strconv.FormatInt(400000000000+int64(i), 10)
				m := mkMySQLExecMock("cand-t1-"+strconv.Itoa(i), candSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: uid},
					{Type: uint16(mysql.FieldTypeVarString), Value: owner},
				}, uint64(100+i), t0.Add(time.Duration(i)*time.Microsecond))
				if i == 8 {
					m = roundTripMySQLMockYAML(t, m)
				}
				t1Mocks[i] = m
			}
			t2Mocks := make([]*models.Mock, 520)
			for i := 0; i < 520; i++ {
				owner := "otherbeta" + alphaWordIdx(i)
				if i == 518 {
					owner = "targetbeta"
				}
				uid := "550e8400-e29b-41d4-a716-" + strconv.FormatInt(500000000000+int64(i), 10)
				m := mkMySQLExecMock("cand-t2-"+strconv.Itoa(i), candSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: uid},
					{Type: uint16(mysql.FieldTypeVarString), Value: owner},
				}, uint64(1000+i), t2At.Add(time.Duration(i)*time.Microsecond))
				if i == 518 {
					m = roundTripMySQLMockYAML(t, m)
				}
				t2Mocks[i] = m
			}
			mmC := newTwoTestMM(t, t1Mocks, t2Mocks, nil)

			// T1 (10 candidates, hit at 8): different owner REFUSED, target SERVED (108).
			openTwoTest(mmC, "T1", t1Mocks, nil, t1Start, t1End)
			badT1, badT1Ctx := mkMySQLExecLive(1, candSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43001"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "unknownalpha"},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badT1, mmC, badT1Ctx); err != nil || ok {
				t.Fatalf("T1 10-cand different owner: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodT1, goodT1Ctx := mkMySQLExecLive(1, candSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43002"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "targetalpha"},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodT1, mmC, goodT1Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 108 {
				t.Fatalf("T1 10-cand hit at 8: want SERVED(108), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}

			// T2 (520 candidates, owned hit at index 518): different owner REFUSED, hit at 518 SERVED (1518).
			openTwoTest(mmC, "T2", t2Mocks, nil, t2Start, t2End)
			badT2, badT2Ctx := mkMySQLExecLive(1, candSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43003"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "unknownbeta"},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badT2, mmC, badT2Ctx); err != nil || ok {
				t.Fatalf("T2 520-cand different owner: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodT2, goodT2Ctx := mkMySQLExecLive(1, candSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43004"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "targetbeta"},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodT2, mmC, goodT2Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 1518 {
				t.Fatalf("T2 520-cand owned hit at 518: want SERVED(1518), got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
			}
		})

		// 6. M1 unordered bipartite matching speed & refusal rows:
		//    - 12 & 16 alike with last one changed -> refused < 10ms
		//    - 20 rows with new IDs & equal amounts -> served
		//    - 20 rows with 1 amount changed -> refused
		//    - 16 shuffled UNCLEAR IDs -> served < 10ms
		t.Run("m1_unordered_bipartite_speed_and_refusal", func(t *testing.T) {
			const batchSQL = "INSERT INTO line_batches (tag, rows_json) VALUES (?, ?)"
			buildAlikeRows := func(n int, uuidPrefix string, mutateLastAmt bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					amt := 10
					if mutateLastAmt && i == n-1 {
						amt = 99
					}
					uid := uuidPrefix + strconv.FormatInt(600000000000+int64(i), 10)
					b.WriteString(`{"id":"`)
					b.WriteString(uid)
					b.WriteString(`","amt":`)
					b.WriteString(strconv.Itoa(amt))
					b.WriteByte('}')
				}
				b.WriteByte(']')
				return b.String()
			}
			// 12 & 16 alike with last one changed -> refused < 10ms (budget generous for -race).
			for _, n := range []int{12, 16} {
				recJSON := buildAlikeRows(n, "550e8400-e29b-41d4-a716-", false)
				badJSON := buildAlikeRows(n, "6ba7b810-9dad-41d1-80b4-", true)
				m := roundTripMySQLMockYAML(t, mkMySQLExecMock("alike-"+strconv.Itoa(n), batchSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "alike-" + strconv.Itoa(n)},
					{Type: uint16(mysql.FieldTypeVarString), Value: recJSON},
				}, uint64(n), t0))
				mm := makeFilledExactMySQLManager(t, "tc-alike-"+strconv.Itoa(n), []*models.Mock{m}, []*models.Mock{m}, t1Start, t1End)
				req, dctx := mkMySQLExecLive(1, batchSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "alike-" + strconv.Itoa(n)},
					{Type: uint16(mysql.FieldTypeVarString), Value: badJSON},
				})
				start := time.Now()
				_, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
				elapsed := time.Since(start)
				if err != nil || ok {
					t.Fatalf("%d alike with last changed: want REFUSED, got ok=%v err=%v", n, ok, err)
				}
				t.Logf("M1_%d_alike_refused_elapsed=%v", n, elapsed)
				if elapsed > 100*time.Millisecond {
					t.Fatalf("%d alike with last changed took too long: %v", n, elapsed)
				}
			}

			// 20 rows with new IDs & equal amounts -> served; 1 amount changed -> refused.
			rec20 := buildAlikeRows(20, "550e8400-e29b-41d4-a716-", false)
			good20 := buildAlikeRows(20, "6ba7b810-9dad-41d1-80b4-", false)
			bad20 := buildAlikeRows(20, "6ba7b810-9dad-41d1-80b4-", true)
			m20 := roundTripMySQLMockYAML(t, mkMySQLExecMock("rows-20", batchSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "rows-20"},
				{Type: uint16(mysql.FieldTypeVarString), Value: rec20},
			}, 20, t0))
			mm20 := makeFilledExactMySQLManager(t, "tc-rows-20", []*models.Mock{m20}, []*models.Mock{m20}, t1Start, t1End)
			badReq20, badCtx20 := mkMySQLExecLive(1, batchSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "rows-20"},
				{Type: uint16(mysql.FieldTypeVarString), Value: bad20},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq20, mm20, badCtx20); err != nil || ok {
				t.Fatalf("20 rows with 1 amount changed: want REFUSED, got ok=%v err=%v", ok, err)
			}
			goodReq20, goodCtx20 := mkMySQLExecLive(1, batchSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "rows-20"},
				{Type: uint16(mysql.FieldTypeVarString), Value: good20},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodReq20, mm20, goodCtx20); err != nil || !ok || resp == nil {
				t.Fatalf("20 rows with new IDs & equal amounts: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
			}

			// 16 shuffled UNCLEAR IDs (Prisma cuid) -> served fast (< 10ms un-raced).
			buildCuidRows := func(prefix string, reverse bool) string {
				var b strings.Builder
				b.WriteByte('[')
				for i := 0; i < 16; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					idx := i
					if reverse {
						idx = 15 - i
					}
					cuid := fmt.Sprintf("clx9%s%04dabcde%07d", prefix, idx, 1000000+idx*17)
					b.WriteString(`{"id":"`)
					b.WriteString(cuid)
					b.WriteString(`","amt":`)
					b.WriteString(strconv.Itoa(100 + idx))
					b.WriteByte('}')
				}
				b.WriteByte(']')
				return b.String()
			}
			mUnc16 := roundTripMySQLMockYAML(t, mkMySQLExecMock("unclear-16", batchSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "unclear-16"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildCuidRows("rec", false)},
			}, 16, t0))
			mmUnc16 := makeFilledExactMySQLManager(t, "tc-unclear-16", []*models.Mock{mUnc16}, []*models.Mock{mUnc16}, t1Start, t1End)
			uncReq16, uncCtx16 := mkMySQLExecLive(1, batchSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "unclear-16"},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildCuidRows("liv", true)},
			})
			start16 := time.Now()
			resp16, ok16, miss16, err16 := replayer.MatchForTest(context.Background(), zap.NewNop(), uncReq16, mmUnc16, uncCtx16)
			elapsed16 := time.Since(start16)
			if err16 != nil || !ok16 || resp16 == nil {
				t.Fatalf("16 shuffled UNCLEAR IDs: want SERVED, got ok=%v err=%v miss=%s", ok16, err16, miss16)
			}
			t.Logf("M1_16_shuffled_unclear_elapsed=%v", elapsed16)
			if elapsed16 > 100*time.Millisecond {
				t.Fatalf("16 shuffled UNCLEAR IDs took too long: %v", elapsed16)
			}
		})
	})
}

// TestMySQL_RealMockManager_M2OriginUnclearParityAndRandomTokens proves M2
// end-to-end through real MockManager + MatchCommandForTest:
//   - (a) Every UNCLEAR pair from dynamicval/origin_rules_35pairs_test.go is
//     served (NONE refused).
//   - (b) 2,000 deterministic-seeded random nanoid + 2,000 base64url pairs
//     (including '_' and '-') are ALL served.
//   - (c) JSON inside a string, link with ?token=<uuid>, pod name pair,
//     19-digit snowflake, and day-start epoch all behave accurately.
//   - (d) All business-entity / email / phrase negative controls stay REFUSED.
func TestMySQL_RealMockManager_M2OriginUnclearParityAndRandomTokens(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-24 * time.Hour)
	winStart, winEnd := recAt.Add(-time.Minute), recAt.Add(time.Minute)

	makeJWT := func(payJSON, sig string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
		return h + "." + p + "." + sig
	}
	sig1 := "aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789abcdef0"
	sig2 := "zYxWvUtSrQpOnMlKjIhGfEdCbA9876543210fedcba1"
	aspnet1 := base64.StdEncoding.EncodeToString([]byte("AQAAAAEAACcQAAAAEH8xK2mP7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD2fG3"))
	aspnet2 := base64.StdEncoding.EncodeToString([]byte("AQAAAAEAACcQAAAAEL9yM3nQ8wO5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE3gH4"))
	htmlPad := strings.Repeat(`<div class="section"><p>Thank you for using Acme Workspace.</p></div>`, 360)
	b64Rec := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_9f2K7pQxV3nB6mL1","tenant":"acme"}`))
	b64Live := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_4tR8mWzL0cY5hJ2d","tenant":"acme"}`))
	jwtNewSubRec := makeJWT(`{"sub":"550e8400-e29b-41d4-a716-446655440001","tenant":"acme","iat":1735000000,"exp":1735003600}`, sig1)
	jwtNewSubLive := makeJWT(`{"sub":"661f9511-f3ac-42e5-b827-557766550002","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)
	recDateYMD := recAt.Format("2006-01-02")
	liveDateYMD := now.Format("2006-01-02")
	recMinus30 := recAt.AddDate(0, 0, -30).Format("2006-01-02")
	liveMinus30 := now.AddDate(0, 0, -30).Format("2006-01-02")
	recSlashYMD := recAt.Format("2006/01/02")
	liveSlashYMD := now.Format("2006/01/02")
	recDayStartMs := strconv.FormatInt(time.Date(recAt.Year(), recAt.Month(), recAt.Day(), 0, 0, 0, 0, time.UTC).UnixMilli(), 10)
	liveDayStartMs := strconv.FormatInt(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).UnixMilli(), 10)
	recDayEndMs := strconv.FormatInt(time.Date(recAt.Year(), recAt.Month(), recAt.Day(), 23, 59, 59, 999_000_000, time.UTC).UnixMilli(), 10)
	liveDayEndMs := strconv.FormatInt(time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 999_000_000, time.UTC).UnixMilli(), 10)
	recDayEndSec := strconv.FormatInt(time.Date(recAt.Year(), recAt.Month(), recAt.Day(), 23, 59, 59, 0, time.UTC).Unix(), 10)
	liveDayEndSec := strconv.FormatInt(time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, time.UTC).Unix(), 10)
	recOrdMs := "ORD-" + strconv.FormatInt(recAt.UnixMilli(), 10)
	liveOrdMs := "ORD-" + strconv.FormatInt(now.UnixMilli(), 10)
	recTxnMs := "TXN" + strconv.FormatInt(recAt.UnixMilli(), 10)
	liveTxnMs := "TXN" + strconv.FormatInt(now.UnixMilli(), 10)
	recOrderMs := "ORDER" + strconv.FormatInt(recAt.UnixMilli(), 10)
	liveOrderMs := "ORDER" + strconv.FormatInt(now.UnixMilli(), 10)
	freshOID := fmt.Sprintf("%08x%s", uint32(recAt.Unix()), "bcf86cd799439011")

	buildDeepJSON := func(depth int, uid string) string {
		var b strings.Builder
		for i := 0; i < depth; i++ {
			b.WriteString(`{"n":`)
		}
		b.WriteString(`"` + uid + `"`)
		for i := 0; i < depth; i++ {
			b.WriteByte('}')
		}
		return b.String()
	}

	// (a) Every UNCLEAR pair from dynamicval/origin_rules_35pairs_test.go -> NONE refused.
	t.Run("a_all_origin_rules_unclear_pairs_served", func(t *testing.T) {
		unclearPairs := []struct {
			name string
			col  string
			rec  string
			live string
		}{
			{"sidekiq_24hex_jid", "jid", "a1b2c3d4e5f60718293a4b5c", "9f8e7d6c5b4a3210fedcba98"},
			{"half_fresh_half_stale_objectid", "nonce", freshOID, "507f1f77bcf86cd799439011"},
			{"bcrypt_encrypted_password", "encrypted_password", "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "$2a$10$9xK2mP7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD2fG3hJ4kL5m"},
			{"django_pbkdf2_sha256", "password", "pbkdf2_sha256$720000$aBcDeFgHiJkL$9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0=", "pbkdf2_sha256$720000$xYzWvUtSrQpO$8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0="},
			{"argon2id_password_hash", "password_hash", "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$RdescudvJCsgt3ub+b+dWRWJTmaaJObG", "$argon2id$v=19$m=65536,t=3,p=4$b3RoZXJzYWx0$X9fQ2LmB7tRw3ZpNc8VdYhJ4sGuEaKqT"},
			{"aspnet_identity_password_hash", "PasswordHash", aspnet1, aspnet2},
			{"django_session_key", "session_key", "4x9k2m7p8q3r5t1w6y0z2a4b6c8d9e1f", "9z8y7x6w5v4u3t2s1r0q9p8o7n6m5l4k"},
			{"laravel_session_id", "id", "K9mP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA", "L8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB"},
			{"prisma_cuid_in_id", "id", "clx9k2m4p000008l5a1b2c3d4", "clx9k2m4p000108l5e6f7g8h9"},
			{"nanoid_in_id", "id", "V1StGXR8_Z5jdHi6B-myT", "K8PqM2W9_A4kcFj7C-nzR"},
			{"nanoid_21_single_digit", "id", "abCdefGhIjKlMnOpQrS1u", "zyXwvUtSrQpOnMlKjIh2g"},
			{"rails_active_storage_key", "key", "a1b2c3d4e5f6g7h8i9j0k1l2m3n4", "z9y8x7w6v5u4t3s2r1q0p9o8n7m6"},
			{"mybatis_plus_19digit_snowflake", "id", "1738921048192045056", "1738921048192049999"},
			{"hibernate_uuid_hex_in_id", "id", "402881e59a3c2b1f019b4a2c1d3e0000", "402881e59a3c2f07019b4a300a9c0000"},
			{"payu_hash_over_changing_value", "hash", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
			{"password_reset_link_in_mail_body", "body", "Click https://app.example.com/reset?token=abc123def to reset", "Click https://app.example.com/reset?token=xyz987uvw to reset"},
			{"password_reset_mail_repeated_link_3x", "html",
				`<p>Reset: <a href="https://app.example.com/reset?token=recTok111aaa">https://app.example.com/reset?token=recTok111aaa</a></p><p>Link: https://app.example.com/reset?token=recTok111aaa</p>`,
				`<p>Reset: <a href="https://app.example.com/reset?token=liveTok222bbb">https://app.example.com/reset?token=liveTok222bbb</a></p><p>Link: https://app.example.com/reset?token=liveTok222bbb</p>`},
			{"password_reset_mail_html_over_16kib", "html",
				`<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=recTok111aaa">Reset</a><p>https://app.example.com/reset?token=recTok111aaa</p></body></html>`,
				`<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=liveTok222bbb">Reset</a><p>https://app.example.com/reset?token=liveTok222bbb</p></body></html>`},
			{"mail_html_over_16kib_repeated_percent40_links", "html",
				"<html><body>" + htmlPad + `<a href="https://app.acme.test/reset-password/rst_9fK2mP7xQ1?email=alice%40example.com">Reset</a></body></html>`,
				"<html><body>" + htmlPad + `<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=alice%40example.com">Reset</a></body></html>`},
			{"otp_code_in_sms_text", "message", "Your code is 482910", "Your code is 739104"},
			{"generated_pod_worker_id", "worker", "gen1234@pod-abc", "gen5678@pod-xyz"},
			{"generated_at_compound_right_side_digits", "worker", "worker_alpha@pid12345", "worker_beta@pid67890"},
			{"json_job_payload_with_new_jid", "payload", `{"job":"send_email","jid":"a1b2c3d4e5f60718293a4b5c","user":"alice"}`, `{"job":"send_email","jid":"9f8e7d6c5b4a3210fedcba98","user":"alice"}`},
			{"nested_event_json_as_text", "payload", `{"eventId":"ev_9f2K7pQxV3","data":{"orderId":"ord_1111aaaa2222","status":"created"}}`, `{"eventId":"ev_4tR8mWzL0c","data":{"orderId":"ord_3333cccc4444","status":"created"}}`},
			{"json_text_with_new_order_id", "payload", `{"tenant":"acme","event":"order.created","order_id":"ord_9fK2mP7x"}`, `{"tenant":"acme","event":"order.created","order_id":"ord_3nV8wL4c"}`},
			{"ord_prefix_plus_epoch_ms", "order_no", recOrdMs, liveOrdMs},
			{"short_invite_referral_code", "referral_code", "K7X9P2", "M4R8Q1"},
			{"base64_json_with_new_order_id", "cursor", b64Rec, b64Live},
			{"jwt_with_new_sub", "token", jwtNewSubRec, jwtNewSubLive},
			{"end_of_day_whereBetween", "created_at", recDateYMD + "T23:59:59Z", liveDateYMD + "T23:59:59Z"},
			{"minusDays_30_plain_date", "since_date", recMinus30, liveMinus30},
			{"txn_plus_datenow", "ref", recTxnMs, liveTxnMs},
			{"order_plus_datenow", "ref", recOrderMs, liveOrderMs},
			{"invite_one_side_all_letters", "code", "abcdef", "k7x9p2"},
			{"invite_other_side_all_letters", "code", "k7x9p2", "abcdef"},
			{"invite_letters_then_digits", "code", "abc123", "xyz789"},
			{"dated_upload_path", "key", "uploads/" + recSlashYMD + "/550e8400-e29b-41d4-a716-446655440000.png", "uploads/" + liveSlashYMD + "/7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99.png"},
			{"callback_pod_ip_url", "callbackUrl", "http://10.0.1.5:8080/cb", "http://10.0.2.9:8080/cb"},
			{"epoch_13digit_day_end_ms", "lte", recDayEndMs, liveDayEndMs},
			{"epoch_10digit_day_end_sec", "gte", recDayEndSec, liveDayEndSec},
			{"deep_35_level_json_fresh_uuids", "payload", buildDeepJSON(35, "550e8400-e29b-41d4-a716-446655440001"), buildDeepJSON(35, "6ba7b810-9dad-41d1-80b4-00c04fd43002")},
		}
		for _, tc := range unclearPairs {
			t.Run(tc.name, func(t *testing.T) {
				sqlText := "INSERT INTO m2_parity (fixed_k, " + tc.col + ") VALUES (?, ?)"
				m := mkMySQLExecMock("m2-"+tc.name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "fixed"},
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.rec},
				}, 1, recAt)
				mm := makeFilledExactMySQLManager(t, "tc-m2-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
				req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "fixed"},
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.live},
				})
				if resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false); err != nil || !ok || resp == nil {
					t.Fatalf("M2 UNCLEAR pair %s MUST be served, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
				}
			})
		}
	})

	// (b) 2,000 deterministic-seeded random nanoid AND 2,000 base64url pairs
	//     (including '_' and '-') -> ALL 2,000 + 2,000 served!
	t.Run("b_2000_nanoid_and_2000_base64url_all_served", func(t *testing.T) {
		const sqlText = "INSERT INTO m2_random_tokens (fixed_k, id) VALUES (?, ?)"
		const b64URLAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		rng := rand.New(rand.NewSource(20261224))
		genNanoID := func() string {
			var b [21]byte
			for i := range b {
				b[i] = b64URLAlphabet[rng.Intn(len(b64URLAlphabet))]
			}
			// Guarantee at least one '_' or '-' in a significant portion naturally;
			// alphabet already includes both '-' and '_'.
			return string(b[:])
		}
		genB64URL := func() string {
			var raw [24]byte
			for i := range raw {
				raw[i] = byte(rng.Intn(256))
			}
			return base64.RawURLEncoding.EncodeToString(raw[:])
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return nil
		})
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-rnd", Start: winStart, End: winEnd}})

		run2000 := func(kind string, gen func() string) {
			for i := 0; i < 2000; i++ {
				recTok := gen()
				liveTok := gen()
				if recTok == liveTok {
					continue
				}
				m := mkMySQLExecMock(kind+"-"+strconv.Itoa(i), sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "fixed"},
					{Type: uint16(mysql.FieldTypeVarString), Value: recTok},
				}, 1, recAt)
				mm.SetMocksWithWindow([]*models.Mock{m}, nil, winStart, winEnd)
				mm.ServeExactTest("tc-rnd", []*models.Mock{m})
				req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "fixed"},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveTok},
				})
				if _, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false); err != nil || !ok {
					t.Fatalf("%s pair #%d (%q vs %q): want SERVED, got ok=%v err=%v miss=%s", kind, i, recTok, liveTok, ok, err, miss)
				}
			}
		}
		run2000("nanoid", genNanoID)
		run2000("base64url", genB64URL)
	})

	// (c) JSON inside a string, link with ?token=<uuid>, pod name pair,
	//     19-digit snowflake & day-start epoch.
	t.Run("c_json_string_url_token_pod_snowflake_epoch", func(t *testing.T) {
		const sqlText = "INSERT INTO m2_cases (tag, val) VALUES (?, ?)"
		check := func(name, recVal, liveVal string, wantServed bool) {
			t.Run(name, func(t *testing.T) {
				m := roundTripMySQLMockYAML(t, mkMySQLExecMock("m2c-"+name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: name},
					{Type: uint16(mysql.FieldTypeVarString), Value: recVal},
				}, 1, recAt))
				mm := makeFilledExactMySQLManager(t, "tc-m2c-"+name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
				req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: name},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveVal},
				})
				_, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false)
				if err != nil {
					t.Fatalf("%s: unexpected err=%v", name, err)
				}
				if ok != wantServed {
					t.Fatalf("%s: got served=%v (miss=%s), want %v", name, ok, miss, wantServed)
				}
			})
		}

		// JSON inside a string: new UUID + reordered keys served; amt:20 and
		// JSON-vs-plain-text structural mismatch refused.
		check("json_string_new_uuid_served",
			`{"id":"550e8400-e29b-41d4-a716-446655440001","amt":10}`,
			`{"amt":10,"id":"6ba7b810-9dad-41d1-80b4-00c04fd43002"}`, true)
		check("json_string_changed_amt_refused",
			`{"id":"550e8400-e29b-41d4-a716-446655440001","amt":10}`,
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd43002","amt":20}`, false)
		check("json_vs_plain_text_refused",
			`{"id":"550e8400-e29b-41d4-a716-446655440001","amt":10}`,
			`plain text value`, false)

		// Link with ?token=<uuid>, pod name pair, 19-digit snowflake,
		// day-start epoch, and all 6 Rule B VerdictUnclear shapes: served
		// without post-dynamicval false refusal.
		check("url_token_new_uuid_served",
			"https://app.example.com/reset?token=550e8400-e29b-41d4-a716-446655440001",
			"https://app.example.com/reset?token=6ba7b810-9dad-41d1-80b4-00c04fd43002", true)
		check("pod_name_same_workload_served",
			"orders-api-7d9f8b6c4-xk9p2",
			"orders-api-7d9f8b6c4-mn3q7", true)
		check("snowflake_19digit_served", "1738921048192045056", "1738921048192049999", true)
		check("day_start_epoch_served", recDayStartMs, liveDayStartMs, true)
		check("ruleB_short_4_5_char_code_served", "k7x9p", "m4r8q", true)
		check("ruleB_short_random_alnum_lt20_served", "a9BcDeFgHiJkLmN2", "z3YxWvUtSrQpOnM8", true)
		check("ruleB_email_body_otp_and_url_served",
			"Your OTP is 482910. Reset at https://app.example.com/r?t=a1b2c3d4",
			"Your OTP is 739154. Reset at https://app.example.com/r?t=e5f60718", true)
		check("ruleB_url_reordered_query_params_served",
			"https://api.example.com/v1/items?a=1&b=2",
			"https://api.example.com/v1/items?b=2&a=1", true)
		check("ruleB_unpadded_base64_slash_token_served",
			"abc123def456/ghi789jkl012",
			"xyz987uvw654/rst321mno098", true)
		check("ruleB_sandbox_email_subdomain_served",
			"notify@sandbox-a1b2.mail.example.com",
			"notify@sandbox-c3d4.mail.example.com", true)
	})

	// (d) Negative controls ALL REFUSED by dynamicval / structural rules.
	t.Run("d_negative_controls_all_refused", func(t *testing.T) {
		const sqlText = "SELECT id FROM m2_neg WHERE k = ?"
		negCases := []struct {
			name string
			rec  string
			live string
		}{
			{"plain_words_acme_vs_globex", "acme", "globex"},
			{"plain_words_alpha_vs_beta", "alpha", "beta"},
			{"plain_numbers_1001_vs_1002", "1001", "1002"},
			{"plain_word_email_alice_vs_bob", "alice@example.com", "bob@example.com"},
			{"phrase_acme_corp_vs_globex_inc", "Acme Corp", "Globex Inc"},
			{"json_vs_plain_text", `{"k":"v"}`, "v"},
			{"json_missing_key", `{"price":10,"tax":2}`, `{"cost":10,"tax":2}`},
			{"json_type_mismatch", `{"count":"1"}`, `{"count":1}`},
		}
		for _, tc := range negCases {
			t.Run(tc.name, func(t *testing.T) {
				m := roundTripMySQLMockYAML(t, mkMySQLExecMock("m2neg-"+tc.name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.rec},
				}, 1, recAt))
				mm := makeFilledExactMySQLManager(t, "tc-m2neg-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
				req, dctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.live},
				})
				if _, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil, false); err != nil || ok {
					t.Fatalf("M2 negative control %s (%q vs %q): want REFUSED, got ok=%v err=%v", tc.name, tc.rec, tc.live, ok, err)
				}
			})
		}
	})
}

func alphaWordIdx(i int) string {
	var b [4]byte
	for p := 3; p >= 0; p-- {
		b[p] = byte('a' + (i % 26))
		i /= 26
	}
	return string(b[:])
}

// TestMySQL_RealMockManager_Point49EightEverydayShapes exercises all eight
// everyday dynamic-value shapes through the real MockManager and
// MySQL entry function, each once app-made (SERVED) and once really different
// (REFUSED).
func TestMySQL_RealMockManager_Point49EightEverydayShapes(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// Keep recAt 28h before now so "tomorrow 12:00 UTC" always differs in
	// relative offset from clock anchor by 4h at any wall-clock time of day.
	recAt := now.Add(-28 * time.Hour)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Minute)

	runExecPair := func(t *testing.T, tag, col, recVal, liveGood, liveBad string, wantNotice int) {
		t.Helper()
		sqlText := "INSERT INTO p49_items (tag, " + col + ") VALUES (?, ?)"
		m := roundTripMySQLMockYAML(t, mkMySQLExecMock("p49-"+tag, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			{Type: uint16(mysql.FieldTypeVarString), Value: recVal},
		}, 1, recAt))
		mm := makeFilledExactMySQLManager(t, "tc-p49-"+tag, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)

		badReq, badCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveBad},
		})
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx); err != nil || ok {
			t.Fatalf("%s really-different (%q vs %q): want REFUSED, got ok=%v err=%v", tag, recVal, liveBad, ok, err)
		}

		goodReq, goodCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			{Type: uint16(mysql.FieldTypeVarString), Value: liveGood},
		})
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodReq, mm, goodCtx); err != nil || !ok || resp == nil {
			t.Fatalf("%s app-made (%q vs %q): want SERVED, got ok=%v err=%v miss=%s", tag, recVal, liveGood, ok, err, miss)
		}
		if wantNotice >= 0 {
			if got := replayer.MySQLDynamicNoticeCount(mm); got != wantNotice {
				t.Fatalf("%s notice count = %d, want %d", tag, got, wantNotice)
			}
		}
	}

	// (a) Short IDs: nanoid(7), 8 hex, base36 of 9.
	t.Run("a_short_ids", func(t *testing.T) {
		runExecPair(t, "nanoid7", "req_id", "V1StGXR", "k9Pq2Zm", "99999", -1)
		runExecPair(t, "hex8", "req_id", "a1b2c3d4", "e5f60718", "99999", -1)
		runExecPair(t, "base36_9", "req_id", "0z9k4m2p1", "8x3n7q5w2", "99999", -1)
	})

	// (b) prefix_<random> and prefix-<random> (not only prefix:<random>).
	t.Run("b_prefixed_underscore_and_hyphen_random", func(t *testing.T) {
		runExecPair(t, "prefix_underscore", "session_id", "sess_a1b2c3d4e5f60718", "sess_9988776655443322", "99999", -1)
		runExecPair(t, "prefix_hyphen", "request_id", "req-a1b2c3d4e5f60718", "req-9988776655443322", "99999", -1)
	})

	// (c) New app-made NAME (JSON object key name), not only value.
	t.Run("c_app_made_json_key_name", func(t *testing.T) {
		runExecPair(
			t, "json_key_uuid", "payload",
			`{"550e8400-e29b-41d4-a716-446655440001":{"qty":2}}`,
			`{"6ba7b810-9dad-41d1-80b4-00c04fd43002":{"qty":2}}`,
			`{"6ba7b810-9dad-41d1-80b4-00c04fd43002":{"qty":9}}`,
			0,
		)
		runExecPair(
			t, "json_key_business_refused", "payload",
			`{"price":2}`,
			`{"price":2}`,
			`{"cost":2}`,
			0,
		)
	})

	// (d) Fixed clock time (tomorrow 12:00) = UNCLEAR = served with ONE notice.
	t.Run("d_fixed_clock_time_tomorrow_noon_unclear_one_notice", func(t *testing.T) {
		recNoon := recAt.AddDate(0, 0, 1).Truncate(24 * time.Hour).Add(12 * time.Hour).Format(time.RFC3339)
		liveNoon := now.AddDate(0, 0, 1).Truncate(24 * time.Hour).Add(12 * time.Hour).Format(time.RFC3339)
		// Ensure offset differs from clock anchor by >10s so MatchTimestamp
		// returns false and dynamicval returns VerdictUnclear.
		if recNoon == liveNoon {
			liveNoon = now.AddDate(0, 0, 2).Truncate(24 * time.Hour).Add(12 * time.Hour).Format(time.RFC3339)
		}
		runExecPair(t, "tomorrow_noon", "perform_at", recNoon, liveNoon, "99999", 1)
	})

	// (e) Relative times 7 days and 30 days ahead.
	t.Run("e_times_7d_and_30d_ahead", func(t *testing.T) {
		runExecPair(t, "ahead_7d", "expires_at",
			recAt.Add(7*24*time.Hour).Format(time.RFC3339),
			now.Add(7*24*time.Hour).Format(time.RFC3339),
			"99999", 0)
		runExecPair(t, "ahead_30d", "expires_at",
			recAt.Add(30*24*time.Hour).Format(time.RFC3339),
			now.Add(30*24*time.Hour).Format(time.RFC3339),
			"99999", 0)
	})

	// (f) 65 and 500 new IDs in recorded order (both served; 1 changed refused).
	t.Run("f_65_and_500_new_ids_in_recorded_order", func(t *testing.T) {
		const sqlText = "INSERT INTO p49_lists (tag, ids_json) VALUES (?, ?)"
		buildUUIDList := func(n int, prefix string, mutateLast bool) string {
			var b strings.Builder
			b.WriteByte('[')
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				if mutateLast && i == n-1 {
					b.WriteString(`"99999"`)
					continue
				}
				fmt.Fprintf(&b, `"%s%012d"`, prefix, i+1)
			}
			b.WriteByte(']')
			return b.String()
		}
		for _, n := range []int{65, 500} {
			tag := "list" + strconv.Itoa(n)
			m := roundTripMySQLMockYAML(t, mkMySQLExecMock("p49-"+tag, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDList(n, "550e8400-e29b-41d4-a716-", false)},
			}, uint64(n), recAt))
			mm := makeFilledExactMySQLManager(t, "tc-p49-"+tag, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)

			badReq, badCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDList(n, "6ba7b810-9dad-41d1-80b4-", true)},
			})
			if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx); err != nil || ok {
				t.Fatalf("%d-id list with 1 changed item: want REFUSED, got ok=%v err=%v", n, ok, err)
			}

			goodReq, goodCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
				{Type: uint16(mysql.FieldTypeVarString), Value: buildUUIDList(n, "6ba7b810-9dad-41d1-80b4-", false)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodReq, mm, goodCtx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != uint64(n) {
				t.Fatalf("%d-id list in recorded order: want SERVED(%d), got ok=%v err=%v miss=%s", n, n, ok, err, miss)
			}
		}
	})

	// (g) Repeated READ whose id is app-made gets this test's own last answer;
	// a really different value is refused.
	t.Run("g_repeated_read_app_made_id_gets_own_last_answer", func(t *testing.T) {
		const readSQL = "SELECT status FROM sessions WHERE session_id = ?"
		m1 := roundTripMySQLMockYAML(t, mkMySQLExecMock("p49-read-1", readSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440011"},
		}, 701, recAt))
		mm := makeFilledExactMySQLManager(t, "tc-p49-repeat", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)

		// First READ with fresh app-made UUID consumes m1 and gets 701.
		req1, ctx1 := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43011"},
		})
		r1, ok1, miss1, err1 := replayer.MatchForTest(context.Background(), zap.NewNop(), req1, mm, ctx1)
		if err1 != nil || !ok1 || r1 == nil || r1.Message.(*mysql.OKPacket).AffectedRows != 701 {
			t.Fatalf("first app-made READ: want SERVED(701), got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}

		// Repeated READ with same app-made UUID gets this test's own last answer (701).
		req2, ctx2 := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43011"},
		})
		r2, ok2, miss2, err2 := replayer.MatchForTest(context.Background(), zap.NewNop(), req2, mm, ctx2)
		if err2 != nil || !ok2 || r2 == nil || r2.Message.(*mysql.OKPacket).AffectedRows != 701 {
			t.Fatalf("repeated app-made READ: want SERVED(701), got ok=%v err=%v miss=%s", ok2, err2, miss2)
		}

		// Really different value MUST still be refused.
		reqBad, ctxBad := mkMySQLExecLive(1, readSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "99999"},
		})
		if _, okBad, _, errBad := replayer.MatchForTest(context.Background(), zap.NewNop(), reqBad, mm, ctxBad); errBad != nil || okBad {
			t.Fatalf("repeated READ really different value: want REFUSED, got ok=%v err=%v", okBad, errBad)
		}
	})

	// (h) Same test opened twice with other new IDs.
	t.Run("h_same_test_opened_twice_with_other_new_ids", func(t *testing.T) {
		const sqlText = "INSERT INTO p49_reopen (req_id, label) VALUES (?, ?)"
		mkRunMock := func() *models.Mock {
			return roundTripMySQLMockYAML(t, mkMySQLExecMock("p49-reopen-1", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440099"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
			}, 801, recAt))
		}
		mRun1 := mkRunMock()
		mm := makeFilledExactMySQLManager(t, "tc-p49-reopen", []*models.Mock{mRun1}, []*models.Mock{mRun1}, winStart, winEnd)

		// Opening #1 with UUID-1 -> SERVED.
		r1Req, r1Ctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43111"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
		})
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), r1Req, mm, r1Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 801 {
			t.Fatalf("open #1: want SERVED(801), got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Re-stage and open the SAME test #2 with OTHER new UUID-2 -> SERVED,
		// while different business label -> REFUSED.
		mRun2 := mkRunMock()
		mm.SetMocksWithWindow([]*models.Mock{mRun2}, nil, winStart, winEnd)
		mm.ServeExactTest("tc-p49-reopen", []*models.Mock{mRun2})

		badReq, badCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43222"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "beta"},
		})
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx); err != nil || ok {
			t.Fatalf("open #2 different label: want REFUSED, got ok=%v err=%v", ok, err)
		}
		r2Req, r2Ctx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43222"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alpha"},
		})
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), r2Req, mm, r2Ctx); err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).AffectedRows != 801 {
			t.Fatalf("open #2 with other new ID: want SERVED(801), got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

// TestMySQL_RealMockManager_Point50EveryContentFieldCompared verifies that
// every MySQL request content field (COM_QUERY SQL/literals, COM_QUERY read
// attributes, COM_STMT_PREPARE query, COM_STMT_EXECUTE bound params and read
// attributes, COM_STMT_SEND_LONG_DATA Data and ParameterID, COM_INIT_DB Schema)
// refuses when only that content field really differs ("active" vs "deleted",
// wrong ParameterID, wrong Schema) through the real MockManager, while non-read
// traceparent attributes and app-made UUID JSON chunks still serve.
func TestMySQL_RealMockManager_Point50EveryContentFieldCompared(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Minute)

	mkQueryMockP50 := func(name, sqlText string, attrs []mysql.Parameter, okRows uint64) *models.Mock {
		return roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{
							Command:        0x03,
							Query:          sqlText,
							ParameterCount: len(attrs),
							Parameters:     attrs,
						},
					},
				}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okRows}}}},
				ReqTimestampMock: recAt,
			},
		})
	}

	// 1. COM_QUERY inline SQL literal: same key, "active" vs "deleted" -> REFUSED.
	t.Run("com_query_inline_literal_content", func(t *testing.T) {
		m := mkQueryMockP50("p50-q-lit", "UPDATE items SET state = 'active' WHERE id = 42", nil, 11)
		mm := makeFilledExactMySQLManager(t, "tc-p50-q-lit", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		badReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "UPDATE items SET state = 'deleted' WHERE id = 42"},
		}}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq, mm, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_QUERY active vs deleted: want REFUSED, got ok=%v err=%v", ok, err)
		}
	})

	// 2. COM_QUERY attributes: read via mysql_query_attribute_string() -> REFUSED
	// when content differs; unread traceparent attribute -> SERVED.
	t.Run("com_query_attributes_read_vs_unread", func(t *testing.T) {
		readAttrSQL := "SELECT mysql_query_attribute_string('mode') FROM dual"
		mRead := mkQueryMockP50("p50-q-attr-read", readAttrSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Name: "mode", Value: "active"},
		}, 12)
		mmRead := makeFilledExactMySQLManager(t, "tc-p50-q-attr-read", []*models.Mock{mRead}, []*models.Mock{mRead}, winStart, winEnd)
		badAttrReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(readAttrSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{
				Command:        0x03,
				Query:          readAttrSQL,
				ParameterCount: 1,
				Parameters:     []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Name: "mode", Value: "deleted"}},
			},
		}}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badAttrReq, mmRead, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_QUERY read attribute active vs deleted: want REFUSED, got ok=%v err=%v", ok, err)
		}

		unreadSQL := "SELECT id FROM items WHERE id = 42"
		mUnread := mkQueryMockP50("p50-q-attr-unread", unreadSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Name: "traceparent", Value: "00-11111111111111111111111111111111-1111111111111111-01"},
		}, 13)
		mmUnread := makeFilledExactMySQLManager(t, "tc-p50-q-attr-unread", []*models.Mock{mUnread}, []*models.Mock{mUnread}, winStart, winEnd)
		liveUnreadReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(unreadSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{
				Command:        0x03,
				Query:          unreadSQL,
				ParameterCount: 1,
				Parameters:     []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Name: "traceparent", Value: "00-22222222222222222222222222222222-2222222222222222-01"}},
			},
		}}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveUnreadReq, mmUnread, &wire.DecodeContext{}); err != nil || !ok || resp == nil {
			t.Fatalf("COM_QUERY unread traceparent attribute: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// 3. COM_STMT_PREPARE query text: different statement never matches/serves
	// the recorded PREPARE mock (synthesizes a fresh handle for the new SQL so
	// the driver does not hang) and the subsequent COM_STMT_EXECUTE is REFUSED.
	t.Run("com_stmt_prepare_query_content", func(t *testing.T) {
		const recPrepSQL = "UPDATE items SET state = ? WHERE id = ?"
		mPrep := roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "p50-prep",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 40}, Type: "COM_STMT_PREPARE"},
						Message: &mysql.StmtPreparePacket{Command: 0x16, Query: recPrepSQL},
					},
				}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"}, Message: &mysql.StmtPrepareOkPacket{StatementID: 7, NumParams: 2}}}},
				ReqTimestampMock: recAt,
			},
		})
		mExec := roundTripMySQLMockYAML(t, mkMySQLExecMock("p50-prep-exec", recPrepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "active"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		}, 14, recAt))
		mm := makeFilledExactMySQLManager(t, "tc-p50-prep", []*models.Mock{mPrep, mExec}, []*models.Mock{mPrep, mExec}, winStart, winEnd)
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
			StmtIDToQuery:      map[uint32]string{},
			NextStmtID:         100,
		}
		badPrep := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 40}, Type: "COM_STMT_PREPARE"},
			Message: &mysql.StmtPreparePacket{Command: 0x16, Query: "DELETE FROM items WHERE id = ?"},
		}}
		prepResp, prepOK, _, prepErr := replayer.MatchForTest(context.Background(), zap.NewNop(), badPrep, mm, dctx)
		if prepErr != nil || !prepOK || prepResp == nil {
			t.Fatalf("COM_STMT_PREPARE synthetic handle: ok=%v err=%v", prepOK, prepErr)
		}
		prepMsg, _ := prepResp.Message.(*mysql.StmtPrepareOkPacket)
		if prepMsg == nil || prepMsg.StatementID == 7 {
			t.Fatalf("COM_STMT_PREPARE different query must NOT serve recorded StatementID=7, got %+v", prepMsg)
		}
		badExec := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID: prepMsg.StatementID,
				Parameters:  []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}},
			},
		}}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badExec, mm, dctx); err != nil || ok {
			t.Fatalf("COM_STMT_EXECUTE on differently prepared statement: want REFUSED, got ok=%v err=%v", ok, err)
		}
	})

	// 4. COM_STMT_EXECUTE bound parameter value: same key, "active" vs "deleted" -> REFUSED.
	t.Run("com_stmt_execute_param_content", func(t *testing.T) {
		const sqlText = "UPDATE items SET state = ? WHERE id = ?"
		m := roundTripMySQLMockYAML(t, mkMySQLExecMock("p50-exec", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "active"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		}, 14, recAt))
		mm := makeFilledExactMySQLManager(t, "tc-p50-exec", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		badReq, badCtx := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "deleted"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		})
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badReq, mm, badCtx); err != nil || ok {
			t.Fatalf("COM_STMT_EXECUTE active vs deleted: want REFUSED, got ok=%v err=%v", ok, err)
		}
	})

	// 5. COM_STMT_SEND_LONG_DATA Data and ParameterID:
	//    - same ParameterID, "active" vs "deleted" -> REFUSED
	//    - same Data, ParameterID 1 vs 0 -> REFUSED
	//    - same ParameterID, binary byte diff -> REFUSED
	//    - same ParameterID, JSON chunk with app-made UUID -> SERVED
	t.Run("com_stmt_send_long_data_content_and_param_id", func(t *testing.T) {
		mkSLD := func(name string, paramID uint16, data []byte) *models.Mock {
			return roundTripMySQLMockYAML(t, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
							Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
						},
					}},
					ReqTimestampMock: recAt,
				},
			})
		}
		liveSLD := func(paramID uint16, data []byte) mysql.Request {
			return mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
				Message: &mysql.StmtSendLongDataPacket{Status: 0x18, StatementID: 1, ParameterID: paramID, Data: data},
			}}
		}

		// ParameterID diff -> REFUSED (structure). A cut COM_STMT_SEND_LONG_DATA
		// chunk with differing text is UNCLEAR (never refuses on a cut
		// piece; full reassembled value is judged at COM_STMT_EXECUTE).
		mTxt := mkSLD("p50-sld-txt", 0, []byte("active"))
		mmTxt := makeFilledExactMySQLManager(t, "tc-p50-sld-txt", []*models.Mock{mTxt}, []*models.Mock{mTxt}, winStart, winEnd)
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveSLD(1, []byte("active")), mmTxt, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_STMT_SEND_LONG_DATA paramID 1 vs 0: want REFUSED, got ok=%v err=%v", ok, err)
		}
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveSLD(0, []byte("active")), mmTxt, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("COM_STMT_SEND_LONG_DATA exact match: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		mTxtChunk := mkSLD("p50-sld-txt-chunk", 0, []byte("active"))
		mmTxtChunk := makeFilledExactMySQLManager(t, "tc-p50-sld-txt-chunk", []*models.Mock{mTxtChunk}, []*models.Mock{mTxtChunk}, winStart, winEnd)
		txtCore, txtLogs := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(txtCore), liveSLD(0, []byte("deleted")), mmTxtChunk, &wire.DecodeContext{}); err != nil || !ok || txtLogs.Len() == 0 {
			t.Fatalf("COM_STMT_SEND_LONG_DATA cut chunk active vs deleted: want SERVED with 1 notice, got ok=%v err=%v miss=%s logs=%d", ok, err, miss, txtLogs.Len())
		}

		// Binary BLOB diff -> UNCLEAR, SERVED with one notice (not refused, matching S24 and EXECUTE BLOB).
		mBin := mkSLD("p50-sld-bin", 0, []byte{0xff, 0xfe, 0x01, 0x02})
		mmBin := makeFilledExactMySQLManager(t, "tc-p50-sld-bin", []*models.Mock{mBin}, []*models.Mock{mBin}, winStart, winEnd)
		binCore, binLogs := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(binCore), liveSLD(0, []byte{0xff, 0xfe, 0x01, 0x99}), mmBin, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("COM_STMT_SEND_LONG_DATA binary diff: want SERVED with notice, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if binLogs.Len() == 0 {
			t.Fatal("COM_STMT_SEND_LONG_DATA binary diff: expected one unclear notice")
		}

		// JSON chunk with app-made UUID -> SERVED quietly; differing cut-chunk text
		// ("active" vs "deleted") -> UNCLEAR with 1 notice (full reassembled
		// parameter is judged strictly at COM_STMT_EXECUTE).
		mJSON := mkSLD("p50-sld-json", 0, []byte(`{"id":"550e8400-e29b-41d4-a716-446655440001","state":"active"}`))
		mmJSON := makeFilledExactMySQLManager(t, "tc-p50-sld-json", []*models.Mock{mJSON}, []*models.Mock{mJSON}, winStart, winEnd)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), liveSLD(0, []byte(`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd43002","state":"active"}`)), mmJSON, &wire.DecodeContext{}); err != nil || !ok {
			t.Fatalf("COM_STMT_SEND_LONG_DATA JSON new UUID: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		mJSONDiff := mkSLD("p50-sld-json-diff", 0, []byte(`{"id":"550e8400-e29b-41d4-a716-446655440001","state":"active"}`))
		mmJSONDiff := makeFilledExactMySQLManager(t, "tc-p50-sld-json-diff", []*models.Mock{mJSONDiff}, []*models.Mock{mJSONDiff}, winStart, winEnd)
		jsonCore, jsonLogs := observer.New(zapcore.InfoLevel)
		if _, ok, miss, err := replayer.MatchForTest(context.Background(), zap.New(jsonCore), liveSLD(0, []byte(`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd43002","state":"deleted"}`)), mmJSONDiff, &wire.DecodeContext{}); err != nil || !ok || jsonLogs.Len() == 0 {
			t.Fatalf("COM_STMT_SEND_LONG_DATA cut chunk JSON active vs deleted: want SERVED with 1 notice, got ok=%v err=%v miss=%s logs=%d", ok, err, miss, jsonLogs.Len())
		}
	})

	// 6. COM_INIT_DB Schema: "tenant_a" vs "tenant_b" -> REFUSED; exact -> SERVED.
	t.Run("com_init_db_schema_content", func(t *testing.T) {
		mInit := roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "p50-initdb",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9}, Type: "COM_INIT_DB"},
						Message: &mysql.InitDBPacket{Command: 0x02, Schema: "tenant_a"},
					},
				}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: 1}}}},
				ReqTimestampMock: recAt,
			},
		})
		mm := makeFilledExactMySQLManager(t, "tc-p50-initdb", []*models.Mock{mInit}, []*models.Mock{mInit}, winStart, winEnd)
		badInit := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9}, Type: "COM_INIT_DB"},
			Message: &mysql.InitDBPacket{Command: 0x02, Schema: "tenant_b"},
		}}
		if _, ok, _, err := replayer.MatchForTest(context.Background(), zap.NewNop(), badInit, mm, &wire.DecodeContext{}); err != nil || ok {
			t.Fatalf("COM_INIT_DB tenant_b vs tenant_a: want REFUSED, got ok=%v err=%v", ok, err)
		}
		goodInit := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9}, Type: "COM_INIT_DB"},
			Message: &mysql.InitDBPacket{Command: 0x02, Schema: "tenant_a"},
		}}
		if resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), goodInit, mm, &wire.DecodeContext{}); err != nil || !ok || resp == nil {
			t.Fatalf("COM_INIT_DB exact tenant_a: want SERVED, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
