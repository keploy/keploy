package replayer

import (
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQL_ColdCacheRead_AllFourContractRules(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	mkQueryMock := func(name, sqlText, dbName, userName, rowVal string, at time.Time) *models.Mock {
		meta := map[string]string{"type": "mocks"}
		if dbName != "" {
			meta["database"] = dbName
		}
		if userName != "" {
			meta["user"] = userName
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: meta,
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comQuery},
					Message: &mysql.QueryPacket{Query: sqlText},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{Info: rowVal},
				}}},
				ReqTimestampMock: at,
			},
		}
	}

	const readSQL = "SELECT rate FROM tax_rates WHERE region = 'us'"
	const writeSQL = "UPDATE tax_rates SET rate = 9 WHERE region = 'us'"
	const lockReadSQL = "SELECT rate FROM tax_rates WHERE region = 'us' FOR UPDATE"

	mStart := mkQueryMock("cc-start", readSQL, "tenant_a", "", "rate-startup", base.Add(-10*time.Second))
	mBefore := mkQueryMock("cc-t1", readSQL, "tenant_a", "", "rate-t1-nearest-before", base.Add(1*time.Second))
	mAfter := mkQueryMock("cc-t3", readSQL, "tenant_a", "", "rate-t3-after", base.Add(20*time.Second))
	mOtherDB := mkQueryMock("cc-tenant-b", readSQL, "tenant_b", "", "rate-tenant-b", base.Add(2*time.Second))
	mUserAlice := mkQueryMock("cc-alice", readSQL, "tenant_a", "alice", "rate-alice", base.Add(3*time.Second))
	mWrite := mkQueryMock("cc-write", writeSQL, "tenant_a", "", "write-ok", base.Add(1*time.Second))

	mkCand := func(m *models.Mock, owner string, idx int) integrations.ColdCacheCandidate {
		return integrations.ColdCacheCandidate{
			Name:       m.Name,
			OwnerTest:  owner,
			RecordedAt: m.Spec.ReqTimestampMock,
			Index:      idx,
			Load:       func() (*models.Mock, error) { return m, nil },
		}
	}

	liveRead := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Type: comQuery},
		Message: &mysql.QueryPacket{Query: readSQL},
	}}

	t.Run("rule1_and_rule4_nearest_before_wins_and_writes_or_intx_refused", func(t *testing.T) {
		set := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{
				mkCand(mStart, "", 0),
				mkCand(mBefore, "test-1", 1),
				mkCand(mAfter, "test-3", 2),
			},
			OpenTest: "test-2",
			Pivot:    2,
		}
		dctx := &wire.DecodeContext{Database: "tenant_a"}
		resp, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, dctx, nil, nil, set, readSQL, nil)
		if !ok || resp == nil || resp.Message.(*mysql.OKPacket).Info != "rate-t1-nearest-before" {
			t.Fatalf("expected nearest-before candidate (rate-t1-nearest-before), got ok=%v resp=%+v", ok, resp)
		}

		// Repeat read must succeed again without consumption (Rule 2).
		resp2, ok2 := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, dctx, nil, nil, set, readSQL, nil)
		if !ok2 || resp2 == nil || resp2.Message.(*mysql.OKPacket).Info != "rate-t1-nearest-before" {
			t.Fatalf("cold-cache read must be non-consuming on repeat, got ok=%v resp=%+v", ok2, resp2)
		}

		// Plain READ inside a transaction (e.g. autocommit=0 SQLAlchemy /
		// Spring @Transactional) is eligible for cold-cache fallback.
		dctxTx := &wire.DecodeContext{Database: "tenant_a", InTx: true}
		if respTx, okTx := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, dctxTx, nil, nil, set, readSQL, nil); !okTx || respTx == nil || respTx.Message.(*mysql.OKPacket).Info != "rate-t1-nearest-before" {
			t.Fatalf("plain in-transaction read should use cold-cache fallback, got ok=%v resp=%+v", okTx, respTx)
		}

		// Write (UPDATE) and locking read (SELECT ... FOR UPDATE) must be refused (Rule 1).
		liveWrite := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: writeSQL},
		}}
		writeSet := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{mkCand(mWrite, "test-1", 0)},
			OpenTest:   "test-2",
			Pivot:      1,
		}
		if _, okW := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveWrite, nil, dctx, nil, nil, writeSet, writeSQL, nil); okW {
			t.Fatal("WRITE statement must never use cold-cache fallback")
		}
		liveLock := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: lockReadSQL},
		}}
		if _, okL := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveLock, nil, dctx, nil, nil, set, lockReadSQL, nil); okL {
			t.Fatal("locking SELECT FOR UPDATE must never use cold-cache fallback")
		}
	})

	t.Run("rule3_two_tenants_two_users_and_unknown_db_isolated", func(t *testing.T) {
		setOtherDB := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{mkCand(mOtherDB, "test-1", 0)},
			OpenTest:   "test-2",
			Pivot:      1,
		}
		// tenant_a must NEVER receive tenant_b's cold-cache answer.
		if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{Database: "tenant_a"}, nil, nil, setOtherDB, readSQL, nil); ok {
			t.Fatal("cross-database cold-cache read (tenant_a reading tenant_b) must be refused")
		}
		// Unknown DB must fail closed.
		if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{Database: "tenant_b", DatabaseUnknown: true}, nil, nil, setOtherDB, readSQL, nil); ok {
			t.Fatal("DatabaseUnknown connection must be refused on cold-cache read")
		}
		// Two-user isolation: candidate scoped to user=alice must be refused when
		// live connection has no matching user or belongs to bob.
		setAlice := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{mkCand(mUserAlice, "test-1", 0)},
			OpenTest:   "test-2",
			Pivot:      1,
		}
		if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{
			Database: "tenant_a",
			Bound:    &models.Mock{Spec: models.MockSpec{Metadata: map[string]string{"user": "bob"}}},
		}, nil, nil, setAlice, readSQL, nil); ok {
			t.Fatal("cross-user cold-cache read (bob reading alice) must be refused")
		}
		if resp, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{
			Database: "tenant_a",
			Bound:    &models.Mock{Spec: models.MockSpec{Metadata: map[string]string{"user": "alice"}}},
		}, nil, nil, setAlice, readSQL, nil); !ok || resp.Message.(*mysql.OKPacket).Info != "rate-alice" {
			t.Fatalf("same-user alice cold-cache read failed: ok=%v resp=%+v", ok, resp)
		}
		// With a single-DB recorded set, a renamed CI database or renamed login
		// (with no proven different user view) must NOT refuse cold-cache SELECT.
		mmSingle := &coldCacheSingleDBStub{mocks: []*models.Mock{mUserAlice}}
		if resp, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, mmSingle, &wire.DecodeContext{
			Database: "tenant_ci_renamed",
			Username: "ci_reader",
		}, nil, nil, setAlice, readSQL, nil); !ok || resp.Message.(*mysql.OKPacket).Info != "rate-alice" {
			t.Fatalf("single-DB renamed CI DB/user cold-cache read: want rate-alice, got ok=%v resp=%+v", ok, resp)
		}

		// Legacy recordings (no database metadata on SELECT, and unnamed
		// COM_STMT_EXECUTE resolved via COM_STMT_PREPARE on same connID) must
		// answer cold-cache reads when the set has <=1 database.
		mLegacyQuery := mkQueryMock("legacy-no-db", readSQL, "", "", "rate-legacy", base.Add(2*time.Second))
		mLegacyQuery.Spec.Metadata["connID"] = "c-legacy"
		mLegacyHS := &models.Mock{
			Kind: models.MySQL,
			Name: "legacy-hs",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config", "connID": "c-legacy"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "HandshakeResponse41"},
					Message: &mysql.HandshakeResponse41Packet{Username: "app", Database: "shop"},
				}}},
			},
		}
		mLegacyPrep := &models.Mock{
			Kind: models.MySQL,
			Name: "legacy-prep",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config", "connID": "c-legacy"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtPrepare},
					Message: &mysql.StmtPreparePacket{Query: "SELECT rate FROM fx WHERE pair = ?"},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: 7},
				}}},
			},
		}
		mLegacyExec := &models.Mock{
			Kind: models.MySQL,
			Name: "legacy-exec",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c-legacy"},
				ReqTimestampMock: base.Add(3 * time.Second),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: comStmtExecute},
					Message: &mysql.StmtExecutePacket{
						StatementID:    7,
						ParameterCount: 1,
						Parameters:     []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "USD/EUR"}},
					},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{Info: "rate-legacy-exec"},
				}}},
			},
		}
		mmLegacy := &coldCacheSingleDBStub{mocks: []*models.Mock{mLegacyHS, mLegacyPrep, mLegacyQuery, mLegacyExec}}
		setLegacyQ := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{mkCand(mLegacyQuery, "test-3", 0)},
			OpenTest:   "test-5",
			Pivot:      1,
		}
		if resp, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, mmLegacy, &wire.DecodeContext{
			Database: "shop",
			Username: "app",
		}, nil, nil, setLegacyQ, readSQL, nil); !ok || resp.Message.(*mysql.OKPacket).Info != "rate-legacy" {
			t.Fatalf("legacy query without database metadata: want rate-legacy, got ok=%v resp=%+v", ok, resp)
		}
		if keys := models.RequestKeys(mLegacyExec); len(keys) == 0 || keys[0] != keyExecute+"<unnamed>" {
			t.Fatalf("legacy unnamed COM_STMT_EXECUTE RequestKeys=%v, want [%s]", keys, keyExecute+"<unnamed>")
		}
		liveExec := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				StatementID:    1,
				ParameterCount: 1,
				Parameters:     []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "USD/EUR"}},
			},
		}}
		setLegacyExec := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{mkCand(mLegacyExec, "test-3", 0)},
			OpenTest:   "test-5",
			Pivot:      1,
		}
		if resp, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveExec, mmLegacy, &wire.DecodeContext{
			Database:      "shop",
			Username:      "app",
			StmtIDToQuery: map[uint32]string{1: "SELECT rate FROM fx WHERE pair = ?"},
		}, nil, nil, setLegacyExec, "SELECT rate FROM fx WHERE pair = ?", nil); !ok || resp.Message.(*mysql.OKPacket).Info != "rate-legacy-exec" {
			t.Fatalf("legacy unnamed COM_STMT_EXECUTE resolved via PREPARE: want rate-legacy-exec, got ok=%v resp=%+v", ok, resp)
		}
	})

	t.Run("rule4_load_error_fails_closed_without_fallthrough", func(t *testing.T) {
		set := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{
				mkCand(mStart, "", 0),
				{
					Name:       "broken-nearest",
					OwnerTest:  "test-1",
					RecordedAt: base.Add(2 * time.Second),
					Index:      1,
					Load:       func() (*models.Mock, error) { return nil, errors.New("disk read failed") },
				},
			},
			OpenTest: "test-2",
			Pivot:    2,
		}
		if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{Database: "tenant_a"}, nil, nil, set, readSQL, nil); ok {
			t.Fatal("Load() error on nearest candidate must fail closed without falling through to earlier candidate")
		}
	})

	t.Run("rule5_s8_restage_mid_load_fails_closed", func(t *testing.T) {
		moved := false
		set := integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{
				{
					Name:       mBefore.Name,
					OwnerTest:  "test-1",
					RecordedAt: mBefore.Spec.ReqTimestampMock,
					Index:      0,
					Load: func() (*models.Mock, error) {
						moved = true
						return mBefore, nil
					},
				},
			},
			OpenTest: "test-2",
			Pivot:    1,
		}
		if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{Database: "tenant_a"}, nil, nil, set, readSQL, func() bool { return moved }); ok {
			t.Fatal("mid-Load restage must fail closed without serving across sets")
		}
	})

	t.Run("rule6_request_keys_registered_and_candidate_metadata_isolation", func(t *testing.T) {
		// models.RequestKeys(models.MySQL) must be registered and match mysqlColdCacheRequestKeys.
		regKeys := models.RequestKeys(mBefore)
		liveKeys, _ := mysqlColdCacheRequestKeys(liveRead, &wire.DecodeContext{Database: "tenant_a"})
		if len(regKeys) == 0 || len(liveKeys) == 0 || regKeys[0] != liveKeys[0] {
			t.Fatalf("models.RequestKeys(mBefore)=%v vs liveKeys=%v; must match for DiskMocks.RangeKeys", regKeys, liveKeys)
		}

		// Candidate taken with databaseUnknown=true or m.Noise must be refused.
		mkBadCand := func(name string, mutate func(*models.Mock)) integrations.ColdCacheSet {
			m := mkQueryMock(name, readSQL, "tenant_a", "", "bad", base.Add(2*time.Second))
			mutate(m)
			return integrations.ColdCacheSet{
				Candidates: []integrations.ColdCacheCandidate{mkCand(m, "test-1", 0)},
				OpenTest:   "test-2",
				Pivot:      1,
			}
		}
		for _, tc := range []struct {
			name   string
			mutate func(*models.Mock)
		}{
			{"cand_databaseUnknown", func(m *models.Mock) { m.Spec.Metadata["databaseUnknown"] = "true" }},
			{"cand_masked_noise", func(m *models.Mock) { m.Noise = []string{"^secret$"} }},
			{"cand_req_body_noise", func(m *models.Mock) { m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}} }},
		} {
			if _, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), liveRead, nil, &wire.DecodeContext{Database: "tenant_a"}, nil, nil, mkBadCand(tc.name, tc.mutate), readSQL, nil); ok {
				t.Fatalf("%s must be refused by cold-cache READ isolation", tc.name)
			}
		}
	})

	t.Run("m7_desc_describe_explain_read_vs_write_cold_cache", func(t *testing.T) {
		for _, tc := range []struct {
			sql      string
			wantRead bool
		}{
			{"DESC users", true},
			{"DESCRIBE users", true},
			{"EXPLAIN users", true},
			{"EXPLAIN SELECT * FROM users WHERE id = 1", true},
			{"EXPLAIN FORMAT=JSON SELECT * FROM users WHERE id = 1", true},
			{"EXPLAIN INSERT INTO users (id) VALUES (1)", false},
			{"EXPLAIN UPDATE users SET name = 'a' WHERE id = 1", false},
			{"EXPLAIN DELETE FROM users WHERE id = 1", false},
			{"EXPLAIN SELECT * FROM users WHERE id = 1 FOR UPDATE", false},
			{"CALL create_order('1')", false},
		} {
			m := mkQueryMock("m7-cc", tc.sql, "tenant_a", "", "cc-ok", base.Add(1*time.Second))
			set := integrations.ColdCacheSet{
				Candidates: []integrations.ColdCacheCandidate{mkCand(m, "test-1", 0)},
				OpenTest:   "test-2",
				Pivot:      1,
			}
			live := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: comQuery},
				Message: &mysql.QueryPacket{Query: tc.sql},
			}}
			_, ok := matchMySQLColdCacheSet(context.Background(), zap.NewNop(), live, nil, &wire.DecodeContext{Database: "tenant_a"}, nil, nil, set, tc.sql, nil)
			if ok != tc.wantRead {
				t.Fatalf("M7 cold-cache %q: got ok=%v, want %v", tc.sql, ok, tc.wantRead)
			}
		}
	})
}

func TestBinaryUUID16AndUnorderedJSONHelpers(t *testing.T) {
	// RFC 4122 v4 UUID raw 16 bytes.
	v4 := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	got, ok := formatBinaryUUID16IfRFC4122(v4)
	if !ok || got != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("formatBinaryUUID16IfRFC4122(v4) = (%q, %v), want canonical v4", got, ok)
	}
	b64 := base64.StdEncoding.EncodeToString(v4)
	rawDec, okDec := decodeBase64Exact16(b64)
	if !okDec || len(rawDec) != 16 {
		t.Fatalf("decodeBase64Exact16(%q) failed: ok=%v len=%d", b64, okDec, len(rawDec))
	}

	// Deterministic v5 UUID and arbitrary non-UUID binary BLOB must return false.
	v5 := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x51, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	if _, ok := formatBinaryUUID16IfRFC4122(v5); ok {
		t.Fatal("v5 deterministic UUID must not be treated as dynamic BINARY(16)")
	}
	pngHeader := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	if _, ok := formatBinaryUUID16IfRFC4122(pngHeader); ok {
		t.Fatal("arbitrary binary PNG bytes must not match RFC 4122 UUID")
	}

	// Unordered JSON array helper matches reordered elements and rejects value diffs.
	if !sameJSONStringValueUnordered(`{"tags":["b","a"],"items":[{"k":1},{"k":2}]}`, `{"items":[{"k":2},{"k":1}],"tags":["a","b"]}`) {
		t.Fatal("sameJSONStringValueUnordered must match reordered JSON arrays & objects")
	}
	if sameJSONStringValueUnordered(`{"tags":["b","a"]}`, `{"tags":["a","c"]}`) {
		t.Fatal("sameJSONStringValueUnordered must reject differing array elements")
	}
}

type coldCacheSingleDBStub struct {
	integrations.MockMemDb
	mocks []*models.Mock
}

func (s *coldCacheSingleDBStub) GetSessionMocks() ([]*models.Mock, error)         { return s.mocks, nil }
func (s *coldCacheSingleDBStub) GetSessionScopedMocks() ([]*models.Mock, error)   { return s.mocks, nil }
func (s *coldCacheSingleDBStub) GetFilteredMocks() ([]*models.Mock, error)        { return nil, nil }
func (s *coldCacheSingleDBStub) GetUnFilteredMocks() ([]*models.Mock, error)      { return s.mocks, nil }
func (s *coldCacheSingleDBStub) GetStartupMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *coldCacheSingleDBStub) GetPerTestMocksInWindow() ([]*models.Mock, error) { return nil, nil }

type scaleAuthStub struct {
	integrations.MockMemDb
	gen    uint64
	rev    uint64
	exact  bool
	mocks  []*models.Mock
	scans  atomic.Int64
	bucket map[any]any
	mu     sync.Mutex
}

func (s *scaleAuthStub) RecordedSetGen() uint64 { return s.gen }
func (s *scaleAuthStub) OutsidePoolRevision(models.Kind) uint64 {
	if s.rev != 0 {
		return s.rev
	}
	return s.gen
}
func (s *scaleAuthStub) ExactServing() bool { return s.exact }
func (s *scaleAuthStub) Keep(slot any, init func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bucket == nil {
		s.bucket = make(map[any]any)
	}
	if v, ok := s.bucket[slot]; ok {
		return v, true
	}
	v := init()
	s.bucket[slot] = v
	return v, true
}
func (s *scaleAuthStub) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.scans.Add(1)
	for _, m := range s.mocks {
		if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			break
		}
	}
	return true, nil
}
func (s *scaleAuthStub) GetSessionMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *scaleAuthStub) GetSessionScopedMocks() ([]*models.Mock, error)   { return nil, nil }
func (s *scaleAuthStub) GetFilteredMocks() ([]*models.Mock, error)        { return nil, nil }
func (s *scaleAuthStub) GetUnFilteredMocks() ([]*models.Mock, error)      { return nil, nil }
func (s *scaleAuthStub) GetStartupMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *scaleAuthStub) GetPerTestMocksInWindow() ([]*models.Mock, error) { return nil, nil }

func TestMySQL_ParallelLoginsZeroSetDecodeAndSingleflightBuild(t *testing.T) {
	const numMocks = 50000
	mocks := make([]*models.Mock, numMocks)
	for i := range mocks {
		mocks[i] = &models.Mock{
			Kind: models.MySQL,
			Name: "m",
			Spec: models.MockSpec{Metadata: map[string]string{"database": "shop", "user": "app"}},
		}
	}
	stub := &scaleAuthStub{gen: 7, mocks: mocks}

	// 1. 32 concurrent logins must trigger ZERO set decodes.
	startLogin := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			noteMySQLLiveAuth(stub, "shop", "app")
		}()
	}
	wg.Wait()
	loginDur := time.Since(startLogin)
	if got := stub.scans.Load(); got != 0 {
		t.Fatalf("32 parallel logins triggered %d set scans, want 0", got)
	}

	// 2. 32 concurrent auth index lookups must run exactly ONE singleflight build.
	startBuild := time.Now()
	idx := getMySQLSetAuthIndex(stub)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx.ensureBuilt(stub)
		}()
	}
	wg.Wait()
	buildDur := time.Since(startBuild)
	if got := stub.scans.Load(); got != 1 {
		t.Fatalf("32 parallel ensureBuilt calls triggered %d set scans, want 1", got)
	}
	t.Logf("M=%d: 32 parallel logins=%v (0 scans), 32 parallel ensureBuilt=%v (1 scan)", numMocks, loginDur, buildDur)
}

func TestMySQLColdCache_ConnUserIndexCachedByRecordedSetGenAcrossBorders(t *testing.T) {
	hs := &models.Mock{
		Kind: models.MySQL,
		Name: "hs-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"connID": "c1", "database": "shop"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "HandshakeResponse41"},
					Message: &mysql.HandshakeResponse41Packet{Username: "app_user", Database: "shop"},
				},
			}},
		},
	}
	cand := &models.Mock{
		Kind: models.MySQL,
		Name: "cmd-1",
		Spec: models.MockSpec{Metadata: map[string]string{"connID": "c1", "database": "shop"}},
	}
	stub := &scaleAuthStub{gen: 9, mocks: []*models.Mock{hs, cand}}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, masked, ambig := recordedLoginUserForMock(stub, cand)
			if u != "app_user" || masked || ambig {
				t.Errorf("recordedLoginUserForMock = (%q, %v, %v), want (app_user, false, false)", u, masked, ambig)
			}
		}()
	}
	wg.Wait()
	if got := stub.scans.Load(); got != 1 {
		t.Fatalf("32 parallel recordedLoginUserForMock calls triggered %d set scans, want 1", got)
	}

	// Exact-serving border view (heldScope with h.elsewhere() returning
	// ElsewhereGeneration) must reuse the same RecordedSetGen-keyed index
	// without triggering additional full-set scans.
	stub.exact = true
	for i := 0; i < 32; i++ {
		stub.rev = integrations.ElsewhereGeneration + uint64(i+1)
		u, masked, ambig := recordedLoginUserForMock(stub, cand)
		if u != "app_user" || masked || ambig {
			t.Fatalf("border call %d: recordedLoginUserForMock = (%q, %v, %v), want (app_user, false, false)", i, u, masked, ambig)
		}
	}
	if got := stub.scans.Load(); got != 1 {
		t.Fatalf("32 exact-serving border calls triggered %d total set scans, want 1", got)
	}
}
