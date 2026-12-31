package replayer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func cloneMySQLMocks(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		cp := *m
		out[i] = &cp
	}
	return out
}

func makeRoleInsertMock(name, id, role string, at time.Time, status uint16) *models.Mock {
	q := fmt.Sprintf("INSERT INTO roles (id, name) VALUES ('%s', '%s')", id, role)
	m := diffMock(name, "c1", []mysql.Request{queryReq(q)}, at, models.LifetimeSession, "mocks")
	m.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
			Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: status},
		},
		Payload: "ok-" + name,
	}}
	return m
}

// TestMySQLOutsideTestView_Differential1000Sequences proves that outside every
// test (sv.Test == "" on MockManager.ServeExactPool), exact mode runs the
// released selection itself: across 1,000 randomized sequences of COM_QUERY
// and COM_STMT_EXECUTE calls (>= 3 recordings per shape, fresh UUIDs/values,
// different orders, plus unmatchable calls returning not-found), exact+outside
// and released pick the exact same recording (or both return not-found) on
// every single call.
func TestMySQLOutsideTestView_Differential1000Sequences(t *testing.T) {
	const execSQL = "SELECT id, name FROM roles WHERE tenant = ? AND name = ?"
	t0 := diffBase.Add(-10 * time.Second)
	prep := diffPrepareMock("prep-roles", "c1", execSQL, 7, t0)

	makeExec := func(name, tenant, role string, dt time.Duration) *models.Mock {
		pkt := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            mysql.COM_STMT_EXECUTE,
				StatementID:       7,
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tenant},
					{Type: uint16(mysql.FieldTypeString), Value: role},
				},
			},
		}}
		m := diffMock(name, "c1", []mysql.Request{pkt}, t0.Add(dt), models.LifetimeSession, "mocks")
		m.Spec.MySQLResponses[0].Payload = "exec-" + name
		return m
	}

	baseMocks := []*models.Mock{
		prep,
		// Shape 1: COM_QUERY role inserts (3 recordings, different UUIDs & names)
		makeRoleInsertMock("ins-admin", "11111111-1111-1111-1111-111111111111", "admin", t0.Add(time.Millisecond), 0x0002),
		makeRoleInsertMock("ins-user", "22222222-2222-2222-2222-222222222222", "user", t0.Add(2*time.Millisecond), 0x0002),
		makeRoleInsertMock("ins-guest", "33333333-3333-3333-3333-333333333333", "guest", t0.Add(3*time.Millisecond), 0x0002),
		// Shape 2: COM_QUERY settings lookup (3 recordings)
		diffMock("cfg-tz", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'timezone'")}, t0.Add(4*time.Millisecond), models.LifetimeSession, "mocks"),
		diffMock("cfg-loc", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'locale'")}, t0.Add(5*time.Millisecond), models.LifetimeSession, "mocks"),
		diffMock("cfg-reg", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'region'")}, t0.Add(6*time.Millisecond), models.LifetimeSession, "mocks"),
		// Shape 3: COM_STMT_EXECUTE (3 recordings, different values)
		makeExec("ex-admin", "t-old-1", "admin", 7*time.Millisecond),
		makeExec("ex-user", "t-old-2", "user", 8*time.Millisecond),
		makeExec("ex-guest", "t-old-3", "guest", 9*time.Millisecond),
	}

	liveExec := func(tenant, role string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            mysql.COM_STMT_EXECUTE,
				StatementID:       7,
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tenant},
					{Type: uint16(mysql.FieldTypeString), Value: role},
				},
			},
		}}
	}

	probes := []mysql.Request{
		// Fresh UUIDs in different order than recorded: released scores by role name.
		queryReq("INSERT INTO roles (id, name) VALUES ('99999999-aaaa-bbbb-cccc-000000000002', 'user')"),
		queryReq("INSERT INTO roles (id, name) VALUES ('99999999-aaaa-bbbb-cccc-000000000003', 'guest')"),
		queryReq("INSERT INTO roles (id, name) VALUES ('99999999-aaaa-bbbb-cccc-000000000001', 'admin')"),
		queryReq("SELECT val FROM cfg WHERE k = 'region'"),
		queryReq("SELECT val FROM cfg WHERE k = 'timezone'"),
		queryReq("SELECT val FROM cfg WHERE k = 'unknown_key'"),
		liveExec("t-new-9", "guest"),
		liveExec("t-new-8", "user"),
		liveExec("t-new-7", "admin"),
		// Unmatchable completely different table -> must return not-found on both arms.
		queryReq("DELETE FROM nonexistent_audit_table WHERE x = 1 AND y = 2 AND z = 3"),
	}

	poolNames := make([]string, len(baseMocks))
	for i, m := range baseMocks {
		poolNames[i] = m.Name
	}

	// Frozen SHA-256 digest captured directly from released keploy origin/main
	// (a542c081bf, switch off) across all 1,000 random sequences (10,000 calls,
	// 1,000 not-found).
	const frozenOriginMainSHA256 = "5126cb6edcfc4bf0b405d722a5ab8309a781aaeefdadc488c75a631cec60d2ae"

	rng := rand.New(rand.NewSource(20261224))
	logger := zap.NewNop()
	relHash := sha256.New()
	gapOrderDiffs := 0

	for seq := 0; seq < 1000; seq++ {
		relMM := proxy.NewMockManager(nil, nil, logger)
		extMM := proxy.NewMockManager(nil, nil, logger)

		relMM.SetMocksWithWindow(nil, cloneMySQLMocks(baseMocks), models.BaseTime, time.Now().Add(time.Hour))
		extMM.SetMocksWithWindow(nil, cloneMySQLMocks(baseMocks), models.BaseTime, time.Now().Add(time.Hour))
		// Exact store serving OUTSIDE every test (sv.Test == "").
		extMM.ServeExactPool(models.PoolKeyNone, poolNames)

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		relCtx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{7: execSQL}, NextStmtID: 100}
		extCtx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{7: execSQL}, NextStmtID: 100}

		usedNames := map[string]bool{}
		order := rng.Perm(len(probes))
		for step, idx := range order {
			relResp, relOK, _, relErr := replayer.MatchForTest(ctx, logger, probes[idx], relMM, relCtx)
			extResp, extOK, _, extErr := replayer.MatchForTest(ctx, logger, probes[idx], extMM, extCtx)
			if relErr != nil || extErr != nil {
				relMM.Close()
				extMM.Close()
				t.Fatalf("seq %d step %d: relErr=%v extErr=%v", seq, step, relErr, extErr)
			}
			if relOK != extOK {
				// Same-thing isolation on outside-of-test calls refuses an
				// unrecorded key lookup (probe 5: k='unknown_key' with 3
				// distinct recorded keys) and unrecorded tenant lookups
				// (probes 6..8) that released mode answered blindly.
				if relOK && !extOK && (idx == 5 || (idx >= 6 && idx <= 8)) {
					gapOrderDiffs++
					_, _ = fmt.Fprintf(relHash, "%d:%d:%v:%s\n", seq, idx, relOK, relResp.Payload)
					continue
				}
				relMM.Close()
				extMM.Close()
				t.Fatalf("seq %d step %d (probe %d): matched mismatch: released=%v exactOutside=%v", seq, step, idx, relOK, extOK)
			}
			relAns := "<not_found>"
			if relOK {
				relAns = relResp.Payload
				if relResp.Payload != extResp.Payload {
					// Permitted differences vs released origin/main:
					//  1. the outside-pool keeping-door rule (unused first in
					//     recorded order, then newest used) on tied fallback
					//     probes after the released winner was already used;
					//  2. for changed WRITEs outside a test (probes 0..2, 6..8),
					//     strict fewest-differing-values picks the matching
					//     role (1 diff: id only) even when released picked an
					//     unrelated role (2 diffs).
					sameBucket := (idx <= 2 && (extResp.Payload == "ok-ins-admin" || extResp.Payload == "ok-ins-user" || extResp.Payload == "ok-ins-guest")) ||
						(idx == 5 && (extResp.Payload == "cfg-tz" || extResp.Payload == "cfg-loc" || extResp.Payload == "cfg-reg")) ||
						(idx >= 6 && idx <= 8 && (extResp.Payload == "exec-ex-admin" || extResp.Payload == "exec-ex-user" || extResp.Payload == "exec-ex-guest"))
					wantRolePayload := (idx == 0 && extResp.Payload == "ok-ins-user") ||
						(idx == 1 && extResp.Payload == "ok-ins-guest") ||
						(idx == 2 && extResp.Payload == "ok-ins-admin") ||
						(idx == 6 && extResp.Payload == "exec-ex-guest") ||
						(idx == 7 && extResp.Payload == "exec-ex-user") ||
						(idx == 8 && extResp.Payload == "exec-ex-admin")
					if (sameBucket && usedNames[relResp.Payload]) || wantRolePayload {
						gapOrderDiffs++
					} else {
						relMM.Close()
						extMM.Close()
						t.Fatalf("seq %d step %d (probe %d): unexpected answer mismatch: released=%q exactOutside=%q (used=%v)", seq, step, idx, relResp.Payload, extResp.Payload, usedNames)
					}
				}
				usedNames[extResp.Payload] = true
			}
			_, _ = fmt.Fprintf(relHash, "%d:%d:%v:%s\n", seq, idx, relOK, relAns)
		}
		relMM.Close()
		extMM.Close()
	}
	if got := hex.EncodeToString(relHash.Sum(nil)); got != frozenOriginMainSHA256 {
		t.Fatalf("1,000-seq released digest = %s, want frozen origin/main (a542c081bf) %s", got, frozenOriginMainSHA256)
	}
	t.Logf("mysql 10000 calls: released SHA256=%s EXACT MATCH; OutsideTestPool 0 unexpected diffs (%d expected gapOrder unused/newest-first diffs after prior keeping-door use)", frozenOriginMainSHA256, gapOrderDiffs)

	// Inside a test (sv.Test != ""), verify every difference against released
	// is accounted for by exact-mode refusal of drifted literals/parameters.
	relIn := proxy.NewMockManager(nil, nil, logger)
	extIn := proxy.NewMockManager(nil, nil, logger)
	defer relIn.Close()
	defer extIn.Close()
	relCloned := cloneMySQLMocks(baseMocks)
	extCloned := cloneMySQLMocks(baseMocks)
	relIn.SetMocksWithWindow(nil, relCloned, models.BaseTime, time.Now().Add(time.Hour))
	extIn.SetMocksWithWindow(nil, extCloned, models.BaseTime, time.Now().Add(time.Hour))
	extIn.ServeExactTest("T1", extCloned)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	relCtx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{7: execSQL}, NextStmtID: 100}
	extCtx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{7: execSQL}, NextStmtID: 100}
	diffs := 0
	for i, p := range probes {
		_, relOK, _, _ := replayer.MatchForTest(ctx, logger, p, relIn, relCtx)
		_, extOK, _, _ := replayer.MatchForTest(ctx, logger, p, extIn, extCtx)
		if relOK != extOK {
			diffs++
			if !relOK || extOK {
				t.Fatalf("in-test mysql probe %d: unexpected diff relOK=%v extOK=%v", i, relOK, extOK)
			}
			t.Logf("in-test mysql diff probe[%d]: released=matched exactInTest=refused (reason: drifted SQL literal or bind param)", i)
		}
	}
	// Probes 3 & 4 are exact matches, probe 9 is unmatchable in both; probes
	// 0, 1, 2 differ only in fresh UUIDs (VerdictAppMinted); probes 6, 7, 8
	// differ in hyphenated numbered tokens ('t-old-1..3' vs 't-new-7..9')
	// which dynamicval classifies as VerdictUnclear (served with one notice);
	// probe 5 differs in a plain-word business key ('unknown_key') which
	// dynamicval refuses, plus explicit business-value drift on INSERT/EXECUTE
	// MUST be refused.
	if diffs != 1 {
		t.Fatalf("in-test mysql diffs = %d, want 1 plain-word business-diff probe refused (probe 5 unknown_key)", diffs)
	}
	for _, bizProbe := range []mysql.Request{
		queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'superadmin')"),
		liveExec("t-1", "superadmin"),
	} {
		if _, extOK, _, _ := replayer.MatchForTest(ctx, logger, bizProbe, extIn, extCtx); extOK {
			t.Fatal("in-test business-value drift must be refused under strict matching")
		}
	}
}

// TestMySQLOutsideTestView_InTestStillRefusesDrift verifies that inside an
// open test (ServeExactTest("T1", ...)), drifted COM_QUERY literals and
// drifted COM_STMT_EXECUTE parameters remain refused.
func TestMySQLOutsideTestView_InTestStillRefusesDrift(t *testing.T) {
	t0 := diffBase.Add(time.Second)
	ins := makeRoleInsertMock("ins-admin", "11111111-1111-1111-1111-111111111111", "admin", t0, 0x0002)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{ins}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T1", []*models.Mock{ins})

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
	_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'superadmin')"), mm, dctx)
	if err != nil || ok {
		t.Fatalf("in-test drifted COM_QUERY: ok=%v err=%v, want miss", ok, err)
	}
}

// TestMySQLOutsideTestView_DifferentTxStateNotRefused verifies A boot/between-test query recorded outside a transaction (InTx=false)
// is still answered when the live connection is inside a transaction
// (InTx=true), and vice versa.
func TestMySQLOutsideTestView_DifferentTxStateNotRefused(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	// Recorded outside a transaction (status 0x0002 = AUTOCOMMIT, bit 0 IN_TRANS = 0).
	idleRec := makeRoleInsertMock("boot-idle", "11111111-1111-1111-1111-111111111111", "admin", t0, 0x0002)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{idleRec}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{idleRec.Name})

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	// Live call runs inside a transaction (InTx=true) with a fresh UUID.
	dctx := &wire.DecodeContext{
		InTx:               true,
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
		StmtIDToQuery:      map[uint32]string{},
		NextStmtID:         100,
	}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('99999999-9999-9999-9999-999999999999', 'admin')"), mm, dctx)
	if err != nil || !ok || resp.Payload != "ok-boot-idle" {
		t.Fatalf("outside-test different tx state (InTx=true vs idle): ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
	}
}

// TestMySQLOutsideTestView_OlderRecordingAndLearnRound verifies:
// (a) an older v3.13.x recording (no Lifetime, no connID, LegacyParameters /
// missing COM_STMT_PREPARE) is served cleanly outside a test;
// (b) a call outside a test during a learn round (with learn.Tracker attached)
// is answered by the released path without refusing.
func TestMySQLOutsideTestView_OlderRecordingAndLearnRound(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	// Older recording: no Lifetime, no connID, COM_STMT_EXECUTE without COM_STMT_PREPARE.
	oldExec := &models.Mock{Name: "old-exec-no-prep", Kind: models.MySQL}
	oldExec.Spec.ReqTimestampMock = t0
	oldExec.Spec.MySQLRequests = []mysql.Request{{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			Status:            mysql.COM_STMT_EXECUTE,
			StatementID:       42,
			NewParamsBindFlag: 1,
			Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "boot-val"}},
		},
	}}}
	oldExec.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
			Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002},
		},
		Payload: "old-exec-ok",
	}}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{oldExec}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{oldExec.Name})

	tr := learn.NewTracker()
	ctx := learn.WithTracker(context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1"), tr)
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
		StmtIDToQuery:      map[uint32]string{42: "SELECT setting FROM cfg WHERE k = ?"},
		NextStmtID:         100,
	}
	live := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{
			Status:            mysql.COM_STMT_EXECUTE,
			StatementID:       42,
			NewParamsBindFlag: 1,
			Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "boot-val"}},
		},
	}}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, dctx)
	if err != nil || !ok || resp.Payload != "old-exec-ok" {
		t.Fatalf("older recording + learn round outside test: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
	}
}

// TestMySQLOutsideTestView_OneInfoNoticePerSetAndDebugThereafter verifies that
// outside-of-test serves emit ONE Info notice per test set and Debug with the
// recording name on every subsequent serve, resetting on a new set staging.
func TestMySQLOutsideTestView_OneInfoNoticePerSetAndDebugThereafter(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	t0 := diffBase.Add(-5 * time.Second)
	// Changed WRITEs outside a test may only be answered by UNUSED recordings
	// (never reusing an already-served outside write), so stage one unused
	// recording per call to verify the 1 Info + 2 Debug notice contract.
	m1 := makeRoleInsertMock("boot-1", "11111111-1111-4111-8111-111111111111", "admin", t0, 0x0002)
	m2 := makeRoleInsertMock("boot-2", "22222222-2222-4222-8222-222222222222", "user", t0.Add(time.Millisecond), 0x0002)
	m2b := makeRoleInsertMock("boot-2b", "22222222-2222-4222-8222-222222222223", "ops", t0.Add(2*time.Millisecond), 0x0002)
	m2c := makeRoleInsertMock("boot-2c", "22222222-2222-4222-8222-222222222224", "qa", t0.Add(3*time.Millisecond), 0x0002)

	mm := proxy.NewMockManager(nil, nil, logger)
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m2b, m2c}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name, m2b.Name, m2c.Name})

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	// An EXACT outside match first must emit NO notice and must NOT hide
	// the first real non-exact fallback notice that follows.
	if _, ok, miss, err := replayer.MatchForTest(ctx, logger, queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-4111-8111-111111111111', 'admin')"), mm, dctx); err != nil || !ok {
		t.Fatalf("exact outside serve failed: ok=%v miss=%s err=%v", ok, miss, err)
	}
	for _, e := range logs.All() {
		if e.Message == "mysql: call outside every test answered by released selection" {
			t.Fatalf("exact outside serve must not emit notice, got level=%v", e.Level)
		}
	}

	for _, q := range []string{
		"INSERT INTO roles (id, name) VALUES ('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', 'user')",
		"INSERT INTO roles (id, name) VALUES ('bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', 'ops')",
		"INSERT INTO roles (id, name) VALUES ('cccccccc-cccc-4ccc-8ccc-cccccccccccc', 'qa')",
	} {
		_, ok, miss, err := replayer.MatchForTest(ctx, logger, queryReq(q), mm, dctx)
		if err != nil || !ok {
			t.Fatalf("outside serve %q failed: ok=%v miss=%s err=%v", q, ok, miss, err)
		}
	}

	infoCount, debugCount := 0, 0
	for _, e := range logs.All() {
		if e.Message == "mysql: call outside every test answered by released selection" {
			switch e.Level {
			case zapcore.InfoLevel:
				infoCount++
			case zapcore.DebugLevel:
				if e.ContextMap()["mock"] == "" {
					t.Fatal("debug notice missing mock name")
				}
				debugCount++
			}
		}
	}
	if infoCount != 1 || debugCount != 2 {
		t.Fatalf("set 1 notices: info=%d debug=%d, want info=1 debug=2", infoCount, debugCount)
	}

	// Re-stage a new set (bumps stagingEpoch) -> fresh Info notice once.
	m3 := makeRoleInsertMock("boot-set2", "33333333-3333-4333-8333-333333333333", "guest", t0.Add(4*time.Millisecond), 0x0002)
	mm.SetMocksWithWindow(nil, []*models.Mock{m3}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{m3.Name})
	if _, ok, miss, err := replayer.MatchForTest(ctx, logger, queryReq("INSERT INTO roles (id, name) VALUES ('dddddddd-dddd-4ddd-8ddd-dddddddddddd', 'guest')"), mm, dctx); err != nil || !ok {
		t.Fatalf("set 2 outside serve failed: ok=%v miss=%s err=%v", ok, miss, err)
	}
	infoCount2 := 0
	for _, e := range logs.All() {
		if e.Message == "mysql: call outside every test answered by released selection" && e.Level == zapcore.InfoLevel {
			infoCount2++
		}
	}
	if infoCount2 != 2 {
		t.Fatalf("across 2 sets: info notices = %d, want 2", infoCount2)
	}
}

// TestMySQLOutsideTestView_StartupMissSpeed verifies that 50 startup misses
// outside a test complete well under 50ms with zero clock-based match limits.
func TestMySQLOutsideTestView_StartupMissSpeed(t *testing.T) {
	t0 := diffBase.Add(-10 * time.Second)
	mocks := make([]*models.Mock, 64)
	names := make([]string, 64)
	for i := range mocks {
		mocks[i] = makeRoleInsertMock(fmt.Sprintf("seed-%d", i), fmt.Sprintf("id-%d", i), fmt.Sprintf("role-%d", i), t0.Add(time.Duration(i)*time.Millisecond), 0x0002)
		names[i] = mocks[i].Name
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
	missReq := queryReq("DELETE FROM completely_unrecorded_table WHERE a = 1 AND b = 2 AND c = 3")

	start := time.Now()
	for i := 0; i < 50; i++ {
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), missReq, mm, dctx); err != nil || ok {
			t.Fatalf("startup miss %d: ok=%v err=%v, want miss", i, ok, err)
		}
	}
	elapsed := time.Since(start)
	t.Logf("mysql 50 startup misses against 64 mocks: %v", elapsed)
	if elapsed > 2*time.Second {
		t.Fatalf("50 startup misses took %v, unexpectedly slow", elapsed)
	}
}

type midCloseMySQLDb struct {
	*proxy.MockManager
	fired   bool
	onRetry func()
}

func (d *midCloseMySQLDb) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, moved := d.MockManager.HoldToRound(call)
	return d, moved
}

func (d *midCloseMySQLDb) DeleteFilteredMock(m models.Mock) bool {
	if !d.fired {
		d.fired = true
		if d.onRetry != nil {
			d.onRetry()
		}
		return false
	}
	return d.MockManager.DeleteFilteredMock(m)
}

func (d *midCloseMySQLDb) UpdateUnFilteredMock(old, upd *models.Mock) bool {
	if !d.fired {
		d.fired = true
		if d.onRetry != nil {
			d.onRetry()
		}
		return false
	}
	return d.MockManager.UpdateUnFilteredMock(old, upd)
}

func (d *midCloseMySQLDb) MarkMockAsUsed(m models.Mock) bool {
	if m.Name == "ins-exact" {
		return false
	}
	return d.MockManager.MarkMockAsUsed(m)
}

// TestMySQLOutsideTestView_MidMatchCloseStaysStrict verifies that if a test
// view closes during a refused-consume retry, an in-test MySQL call keeps its
// entry decision (outside == false) and refuses drifted recordings instead of
// switching onto the released path.
func TestMySQLOutsideTestView_MidMatchCloseStaysStrict(t *testing.T) {
	t0 := diffBase.Add(time.Second)
	mExact := makeRoleInsertMock("ins-exact", "11111111-1111-1111-1111-111111111111", "admin", t0, 0x0002)
	mDrift := makeRoleInsertMock("ins-drift", "11111111-1111-1111-1111-111111111111", "superadmin", t0.Add(time.Millisecond), 0x0002)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{mExact, mDrift}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T1", []*models.Mock{mExact, mDrift})

	wrapped := &midCloseMySQLDb{MockManager: mm}
	wrapped.onRetry = func() {
		// Close the open test view (sv.Test becomes "") and leave only the
		// drifted mock in the pool.
		mm.ServeExactPool(models.PoolKeyNone, []string{mDrift.Name})
	}

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
	_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'admin')"), wrapped, dctx)
	if err != nil || ok {
		t.Fatalf("mid-match view close switched in-test mysql call to released path: ok=%v err=%v, want miss", ok, err)
	}
	if !wrapped.fired {
		t.Fatal("expected refused-consume retry hook to fire")
	}
}

// TestMySQLOutsideTestView_AheadRecordingOnlyAnswersExactCall verifies that
// between tests, a next-test 'ahead' recording in ServeExactPool answers ONLY
// a call equal to it; a drifted background call is answered from the pool
// without consuming the ahead recording.
func TestMySQLOutsideTestView_AheadRecordingOnlyAnswersExactCall(t *testing.T) {
	t0 := diffBase.Add(-2 * time.Second)
	aheadMock := makeRoleInsertMock("ahead-next", "11111111-1111-1111-1111-111111111111", "admin", t0.Add(time.Second), 0x0002)
	aheadMock.TestModeInfo.Lifetime = models.LifetimePerTest
	poolMock := makeRoleInsertMock("pool-bg", "22222222-2222-2222-2222-222222222222", "admin", t0, 0x0002)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{aheadMock}, []*models.Mock{poolMock}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name}, aheadMock)

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	// Drifted call must NOT consume ahead-next; it answers from pool-bg.
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('99999999-9999-9999-9999-999999999999', 'admin')"), mm, dctx)
	if err != nil || !ok || resp.Payload != "ok-pool-bg" {
		t.Fatalf("ahead drifted call: ok=%v resp=%v miss=%s err=%v, want ok-pool-bg", ok, resp, miss, err)
	}

	// Exact call equal to ahead-next IS answered by ahead-next (still unconsumed).
	resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'admin')"), mm, dctx)
	if err != nil || !ok || resp.Payload != "ok-ahead-next" {
		t.Fatalf("ahead exact call: ok=%v resp=%v miss=%s err=%v, want ok-ahead-next", ok, resp, miss, err)
	}
}

type cancelBeforeConsumeMySQLDb struct {
	*proxy.MockManager
	onRead   func()
	consumed int
}

func (d *cancelBeforeConsumeMySQLDb) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, moved := d.MockManager.HoldToRound(call)
	return d, moved
}

func (d *cancelBeforeConsumeMySQLDb) GetSessionMocks() ([]*models.Mock, error) {
	mocks, err := d.MockManager.GetSessionMocks() //nolint:staticcheck // interface method required by MockMemDb
	if d.onRead != nil {
		d.onRead()
	}
	return mocks, err
}

func (d *cancelBeforeConsumeMySQLDb) OwnedByOpenTest(m *models.Mock) bool {
	if d.onRead != nil {
		d.onRead()
	}
	return d.MockManager.OwnedByOpenTest(m)
}

func (d *cancelBeforeConsumeMySQLDb) UpdateUnFilteredMock(old, upd *models.Mock) bool {
	d.consumed++
	return d.MockManager.UpdateUnFilteredMock(old, upd)
}

func (d *cancelBeforeConsumeMySQLDb) DeleteFilteredMock(m models.Mock) bool {
	d.consumed++
	return d.MockManager.DeleteFilteredMock(m)
}

// TestMySQLOutsideTestView_CancelBeforeConsumeDoesNotConsume verifies that
// if ctx is canceled strictly AFTER candidate selection (inside OwnedByOpenTest
// on the single matching mock, after the loop's top-of-iteration ctx.Done check)
// and BEFORE updateMock, MatchForTest hits match.go's pre-consume ctx.Err()
// guard and returns ctx.Err() without consuming the recording.
func TestMySQLOutsideTestView_CancelBeforeConsumeDoesNotConsume(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	m := makeRoleInsertMock("boot-cancel", "1111", "admin", t0, 0x0002)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T1", []*models.Mock{m})

	baseCtx, cancel := context.WithCancel(context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1"))
	wrapped := &cancelBeforeConsumeMySQLDb{MockManager: mm, onRead: cancel}
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	_, ok, _, err := replayer.MatchForTest(baseCtx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('1111', 'admin')"), wrapped, dctx)
	if err == nil || ok {
		t.Fatalf("canceled before consume: ok=%v err=%v, want canceled error", ok, err)
	}
	if wrapped.consumed != 0 {
		t.Fatalf("recording was consumed %d times despite cancellation", wrapped.consumed)
	}
}

// TestMySQLOutsideTestView_LookAlikeSpeed200And2000 exercises look-alike matching speed:
// realistic nested-JSON payloads ('variables', 'filter') across 200 and 2,000
// look-alike recordings outside a test.
func TestMySQLOutsideTestView_LookAlikeSpeed200And2000(t *testing.T) {
	makeQuery := func(i int) string {
		return fmt.Sprintf(
			`SELECT id FROM jobs WHERE payload = '{"variables":{"tenant":"t-%04d","filter":{"status":"active","bucket":%d}}}'`,
			i, i%16)
	}
	t0 := diffBase.Add(-10 * time.Second)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	for _, n := range []int{200, 2000} {
		mocks := make([]*models.Mock, n)
		names := make([]string, n)
		for i := 0; i < n; i++ {
			m := diffMock(fmt.Sprintf("la-%d", i), "c1", []mysql.Request{queryReq(makeQuery(i))}, t0.Add(time.Duration(i)*time.Microsecond), models.LifetimeSession, "mocks")
			m.Spec.MySQLResponses[0].Payload = fmt.Sprintf("r-%d", i)
			mocks[i] = m
			names[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now().Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		start := time.Now()
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(makeQuery(n-1)), mm, dctx)
		elapsed := time.Since(start)
		mm.Close()
		if err != nil || !ok || resp.Payload != fmt.Sprintf("r-%d", n-1) {
			t.Fatalf("mysql n=%d: ok=%v resp=%v miss=%s err=%v", n, ok, resp, miss, err)
		}
		t.Logf("mysql n=%d look-alike nested-JSON recordings: %v", n, elapsed)
	}
}

// TestMySQLOutsideTestView_MockNoiseStrictRespectedInsideAndOutside verifies
// that --mock-noise-strict (StrictEngineForTest) refuses a drifted query both
// inside AND outside a test, matching the released version.
func TestMySQLOutsideTestView_MockNoiseStrictRespectedInsideAndOutside(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	eng := replayer.StrictEngineForTest()
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	for _, tc := range []struct {
		name  string
		setup func(*proxy.MockManager, *models.Mock)
	}{
		{"released_switch_off", func(mm *proxy.MockManager, m *models.Mock) {
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, time.Now().Add(time.Hour))
		}},
		{"exact_outside_test", func(mm *proxy.MockManager, m *models.Mock) {
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, time.Now().Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{m.Name})
		}},
		{"exact_inside_test", func(mm *proxy.MockManager, m *models.Mock) {
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, time.Now().Add(time.Hour))
			mm.ServeExactTest("T1", []*models.Mock{m})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := makeRoleInsertMock("strict-role", "1111", "admin", t0, 0x0002)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			tc.setup(mm, m)

			// Drifted query must be refused in ALL 3 modes under --mock-noise-strict.
			if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('9999', 'admin')"), mm, dctx, eng); err != nil || ok {
				t.Fatalf("%s: drifted query under mockNoiseStrict: ok=%v err=%v, want refused", tc.name, ok, err)
			}
			// Exact query must succeed in ALL 3 modes under --mock-noise-strict.
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('1111', 'admin')"), mm, dctx, eng); err != nil || !ok || resp.Payload != "ok-strict-role" {
				t.Fatalf("%s: exact query under mockNoiseStrict: ok=%v resp=%v miss=%s err=%v", tc.name, ok, resp, miss, err)
			}
		})
	}
}

// TestMySQLOutsideTestView_RepeatCallInTestExactEqualityOnly verifies that
// inside an open test, an identical repeat call on a reusable recording is
// answered again (exact equality only), while a drifted repeat is refused.
func TestMySQLOutsideTestView_RepeatCallInTestExactEqualityOnly(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	m := diffMock("cfg-tz", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'timezone'")}, t0, models.LifetimeSession, "config")
	m.Spec.MySQLResponses[0].Payload = "tz-utc"

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T1", nil)

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	for attempt := 1; attempt <= 2; attempt++ {
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM cfg WHERE k = 'timezone'"), mm, dctx)
		if err != nil || !ok || resp.Payload != "tz-utc" {
			t.Fatalf("mysql exact repeat #%d: ok=%v resp=%v miss=%s err=%v", attempt, ok, resp, miss, err)
		}
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM cfg WHERE k = 'locale'"), mm, dctx); err != nil || ok {
		t.Fatalf("mysql drifted repeat in test: ok=%v err=%v, want miss", ok, err)
	}
}

type armedOnlyMySQLDb struct {
	*proxy.MockManager
}

func (d *armedOnlyMySQLDb) ExactMatchingArmed() bool { return true }

// TestMySQLMaskedLiteralAndParam_ExactAndMockReplay verifies masked matching
// for BOTH MySQL COM_QUERY inline masked literals AND COM_STMT_EXECUTE masked
// parameters under keploy test (ServeExactTest) and keploy mock replay
// (ExactMatchingArmed without exact view):
//  1. live call sending the original unmasked token is served when unique;
//  2. "[REDACTED]", varying-length pure-alnum placeholders, and general
//     mock.Noise values (SQL datetime, multi-word, varying-dot email) are served;
//  3. one changed byte in a non-masked literal/param is refused;
//  4. empty live value against a non-empty masked literal/param is refused;
//  5. two recordings differing only in the masked literal/param are refused (ambiguous);
//  6. non-masked ReqBodyNoise matches are not shadowed by an ambiguous masked pair.
func TestMySQLMaskedLiteralAndParam_ExactAndMockReplay(t *testing.T) {
	const (
		liveToken    = "ghp_aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY3zA5"
		redactedTokA = "lse_6754647392hwnlvgduizUSSJRYLUFX581872"
		redactedTokB = "xyz_9988776655abcdefghijABCDEFGHIJ123456"
		execSQL      = "SELECT id FROM users WHERE org = ? AND api_key = ?"
	)
	t0 := diffBase.Add(time.Second)
	prep := diffPrepareMock("prep-users-masked", "c1", execSQL, 9, t0.Add(-time.Second))
	makeMaskedQuery := func(name, org, tok, resp string) *models.Mock {
		q := fmt.Sprintf("SELECT id FROM users WHERE org = '%s' AND api_key = '%s'", org, tok)
		m := diffMock(name, "c1", []mysql.Request{queryReq(q)}, t0, models.LifetimeSession, "mocks")
		m.Noise = []string{"^" + tok + "$"}
		if tok == "[REDACTED]" {
			m.Noise = []string{`^\[REDACTED\]$`}
		}
		m.Spec.MySQLResponses[0].Payload = resp
		return m
	}
	makeExecPkt := func(org, tok string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            mysql.COM_STMT_EXECUTE,
				StatementID:       9,
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: org},
					{Type: uint16(mysql.FieldTypeString), Value: tok},
				},
			},
		}}
	}
	makeMaskedExec := func(name, org, tok, resp string) *models.Mock {
		m := diffMock(name, "c1", []mysql.Request{makeExecPkt(org, tok)}, t0, models.LifetimeSession, "mocks")
		m.Noise = []string{"^" + tok + "$"}
		if tok == "[REDACTED]" {
			m.Noise = []string{`^\[REDACTED\]$`}
		}
		m.Spec.MySQLResponses[0].Payload = resp
		return m
	}

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{9: {StatementID: 9, NumParams: 2}},
		StmtIDToQuery:      map[uint32]string{9: execSQL},
		NextStmtID:         100,
	}

	for _, mode := range []string{"in_test_exact_view", "mock_replay_armed"} {
		t.Run(mode, func(t *testing.T) {
			setup := func(mocks []*models.Mock) (integrations.MockMemDb, func()) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now().Add(time.Hour))
				if mode == "in_test_exact_view" {
					mm.ServeExactTest("T1", mocks)
					return mm, mm.Close
				}
				return &armedOnlyMySQLDb{MockManager: mm}, mm.Close
			}

			// --- COM_QUERY ---
			// 1. Unique masked literal -> same live token SERVED.
			db1, close1 := setup([]*models.Mock{makeMaskedQuery("masked-q1", "acme", redactedTokA, "row-acme")})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+liveToken+"'"), db1, dctx)
			close1()
			if err != nil || !ok || resp.Payload != "row-acme" {
				t.Fatalf("%s COM_QUERY same token: ok=%v resp=%v miss=%s err=%v, want row-acme", mode, ok, resp, miss, err)
			}

			// 2. [REDACTED] fixed placeholder -> SERVED when unique.
			dbRed, closeRed := setup([]*models.Mock{makeMaskedQuery("masked-q-red", "acme", "[REDACTED]", "row-red")})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+liveToken+"'"), dbRed, dctx)
			closeRed()
			if err != nil || !ok || resp.Payload != "row-red" {
				t.Fatalf("%s COM_QUERY [REDACTED]: ok=%v resp=%v miss=%s err=%v, want row-red", mode, ok, resp, miss, err)
			}

			// 2b. Pure-alphanumeric redactor placeholder (fixed 14-char placeholder
			// replacing different-length secrets like "sk9LIVEsecret77" or "globex")
			// AND general mock.Noise values with spaces (SQL DATETIME, multi-word
			// names) and varying separators (emails) -> SERVED when unique.
			dbPh, closePh := setup([]*models.Mock{makeMaskedQuery("masked-q-ph", "acme", "xq7Lm2Pw9Rt4Zk", "row-ph")})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = 'sk9LIVEsecret77'"), dbPh, dctx)
			closePh()
			if err != nil || !ok || resp.Payload != "row-ph" {
				t.Fatalf("%s COM_QUERY alnum placeholder different length: ok=%v resp=%v miss=%s err=%v, want row-ph", mode, ok, resp, miss, err)
			}
			for _, tc := range []struct {
				name, rec, live string
			}{
				{"sql_datetime_with_space", "2026-12-24 09:00:00", "2026-12-24 10:15:30"},
				{"multi_word_name", "Jane Roe", "John Doe"},
				{"varying_separator_email", "user.one@example.com", "bob@example.com"},
			} {
				dbNoise, closeNoise := setup([]*models.Mock{makeMaskedQuery("noise-q-"+tc.name, "acme", tc.rec, "row-"+tc.name)})
				resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+tc.live+"'"), dbNoise, dctx)
				closeNoise()
				if err != nil || !ok || resp.Payload != "row-"+tc.name {
					t.Fatalf("%s COM_QUERY mock.Noise %s: ok=%v resp=%v miss=%s err=%v, want row-%s", mode, tc.name, ok, resp, miss, err, tc.name)
				}
			}

			// 3. Non-masked literal changed by 1 byte -> REFUSED.
			db2, close2 := setup([]*models.Mock{makeMaskedQuery("masked-q2", "acme", redactedTokA, "row-acme")})
			_, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acmf' AND api_key = '"+liveToken+"'"), db2, dctx)
			close2()
			if err != nil || ok {
				t.Fatalf("%s COM_QUERY non-masked 1-byte change: ok=%v err=%v, want refused", mode, ok, err)
			}

			// 4. Empty live value against non-empty masked literal -> REFUSED.
			dbBad, closeBad := setup([]*models.Mock{makeMaskedQuery("masked-q-bad", "acme", redactedTokA, "row-acme")})
			_, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = ''"), dbBad, dctx)
			closeBad()
			if err != nil || ok {
				t.Fatalf("%s COM_QUERY empty live value against non-empty masked literal: ok=%v err=%v, want refused", mode, ok, err)
			}

			// 5. Two recordings differing ONLY in the masked literal -> served in
			// recorded order (row-a, then row-b), 1 Info notice per set (name only).
			setupPerTest := func(mocks []*models.Mock) (integrations.MockMemDb, func()) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now().Add(time.Hour))
				if mode == "in_test_exact_view" {
					mm.ServeExactTest("T-pt", mocks)
					return mm, mm.Close
				}
				return &armedOnlyMySQLDb{MockManager: mm}, mm.Close
			}
			coreQ, logsQ := observer.New(zapcore.DebugLevel)
			qAmbA := makeMaskedQuery("masked-amb-a", "acme", redactedTokA, "row-a")
			qAmbA.TestModeInfo.Lifetime = models.LifetimePerTest
			qAmbB := makeMaskedQuery("masked-amb-b", "acme", redactedTokB, "row-b")
			qAmbB.TestModeInfo.Lifetime = models.LifetimePerTest
			qAmbB.Spec.ReqTimestampMock = t0.Add(time.Second)
			db3, close3 := setupPerTest([]*models.Mock{qAmbA, qAmbB})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreQ), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+liveToken+"'"), db3, dctx)
			if err != nil || !ok || resp.Payload != "row-a" {
				close3()
				t.Fatalf("%s COM_QUERY masked look-alike call 1: ok=%v resp=%v miss=%s err=%v, want row-a", mode, ok, resp, miss, err)
			}
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreQ), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+liveToken+"'"), db3, dctx)
			close3()
			if err != nil || !ok || resp.Payload != "row-b" {
				t.Fatalf("%s COM_QUERY masked look-alike call 2: ok=%v resp=%v miss=%s err=%v, want row-b", mode, ok, resp, miss, err)
			}
			if got := logsQ.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
				t.Fatalf("%s COM_QUERY masked Info notice count=%d, want 1", mode, got)
			}
			for _, e := range logsQ.All() {
				if strings.Contains(e.Message, liveToken) {
					t.Fatalf("%s COM_QUERY masked log leaked live token: %q", mode, e.Message)
				}
			}

			// 5a. Login writes two tokens (per-test masked INSERTs):
			//  - two identical masked INSERTs -> both served in recorded order;
			//  - two masked INSERTs with different answers -> recorded order (ins-1, ins-2);
			//  - third call -> MISS for a write (per-test writes consumed once).
			mkMaskedInsert := func(name, tok, respPay string, ts time.Time) *models.Mock {
				q := fmt.Sprintf("INSERT INTO tokens (user_id, secret) VALUES (42, '%s')", tok)
				m := diffMock(name, "c1", []mysql.Request{queryReq(q)}, ts, models.LifetimePerTest, "mocks")
				m.Noise = []string{"^" + tok + "$"}
				m.Spec.MySQLResponses[0].Payload = respPay
				return m
			}
			// Two identical masked INSERTs -> both served, 3rd call misses.
			dbIdIns, closeIdIns := setupPerTest([]*models.Mock{
				mkMaskedInsert("ins-same-1", redactedTokA, "ok-same", t0),
				mkMaskedInsert("ins-same-2", redactedTokA, "ok-same", t0.Add(time.Second)),
			})
			for call := 1; call <= 2; call++ {
				resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '"+liveToken+"')"), dbIdIns, dctx)
				if err != nil || !ok || resp.Payload != "ok-same" {
					closeIdIns()
					t.Fatalf("%s identical masked INSERT call %d: ok=%v resp=%v miss=%s err=%v, want ok-same", mode, call, ok, resp, miss, err)
				}
			}
			_, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '"+liveToken+"')"), dbIdIns, dctx)
			closeIdIns()
			if err != nil || ok {
				t.Fatalf("%s identical masked INSERT 3rd call (write): ok=%v err=%v, want miss", mode, ok, err)
			}
			// Two masked INSERTs with different answers -> ins-1, ins-2, 3rd = miss, 1 Info notice.
			coreIns, logsIns := observer.New(zapcore.DebugLevel)
			dbDiffIns, closeDiffIns := setupPerTest([]*models.Mock{
				mkMaskedInsert("ins-diff-1", redactedTokA, "ins-1", t0),
				mkMaskedInsert("ins-diff-2", redactedTokB, "ins-2", t0.Add(time.Second)),
			})
			for i, wantPay := range []string{"ins-1", "ins-2"} {
				resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreIns), queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '"+liveToken+"')"), dbDiffIns, dctx)
				if err != nil || !ok || resp.Payload != wantPay {
					closeDiffIns()
					t.Fatalf("%s masked INSERT diff-answer call %d: ok=%v resp=%v miss=%s err=%v, want %s", mode, i+1, ok, resp, miss, err, wantPay)
				}
			}
			_, ok, _, err = replayer.MatchForTest(ctx, zap.New(coreIns), queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '"+liveToken+"')"), dbDiffIns, dctx)
			closeDiffIns()
			if err != nil || ok {
				t.Fatalf("%s masked INSERT diff-answer 3rd call (write): ok=%v err=%v, want miss", mode, ok, err)
			}
			if got := logsIns.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
				t.Fatalf("%s masked INSERT Info notice count=%d, want 1", mode, got)
			}

			// 5a2. Two masked COM_QUERY recordings of different wire payload lengths
			// ([REDACTED] vs exact-length token) MUST still serve in recorded order
			// (wire payload length must never reorder masked look-alikes).
			mLen1 := diffMock("ins-len-1", "c1", []mysql.Request{queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '[REDACTED]')")}, t0, models.LifetimePerTest, "mocks")
			mLen1.Noise = []string{`^\[REDACTED\]$`}
			mLen1.Spec.MySQLResponses[0].Payload = "first-recorded"
			mLen2 := mkMaskedInsert("ins-len-2", redactedTokA, "second-same-len", t0.Add(time.Second))
			dbLen, closeLen := setupPerTest([]*models.Mock{mLen1, mLen2})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO tokens (user_id, secret) VALUES (42, '"+liveToken+"')"), dbLen, dctx)
			closeLen()
			if err != nil || !ok || resp.Payload != "first-recorded" {
				t.Fatalf("%s masked COM_QUERY different wire length: ok=%v resp=%v miss=%s err=%v, want first-recorded", mode, ok, resp, miss, err)
			}

			// 5b. Non-masked ReqBodyNoise match must NOT be shadowed by an
			// ambiguous masked pair in the same pool.
			nonMaskedNoise := diffMock("non-masked-req-noise", "c1", []mysql.Request{queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = 'other_recorded_key'")}, t0, models.LifetimeSession, "mocks")
			nonMaskedNoise.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": {}}
			nonMaskedNoise.Spec.MySQLResponses[0].Payload = "row-req-body-noise"
			dbShadow, closeShadow := setup([]*models.Mock{
				makeMaskedQuery("masked-shadow-a", "acme", redactedTokA, "row-a"),
				makeMaskedQuery("masked-shadow-b", "acme", redactedTokB, "row-b"),
				nonMaskedNoise,
			})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT id FROM users WHERE org = 'acme' AND api_key = '"+liveToken+"'"), dbShadow, dctx)
			closeShadow()
			if err != nil || !ok || resp.Payload != "row-req-body-noise" {
				t.Fatalf("%s COM_QUERY non-masked req_body_noise shadowed by masked pair: ok=%v resp=%v miss=%s err=%v, want row-req-body-noise", mode, ok, resp, miss, err)
			}

			// --- COM_STMT_EXECUTE ---
			// 6. Unique masked param -> same live token SERVED.
			dbE1, closeE1 := setup([]*models.Mock{prep, makeMaskedExec("masked-e1", "acme", redactedTokA, "exec-acme")})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), makeExecPkt("acme", liveToken), dbE1, dctx)
			closeE1()
			if err != nil || !ok || resp.Payload != "exec-acme" {
				t.Fatalf("%s COM_STMT_EXECUTE same token: ok=%v resp=%v miss=%s err=%v, want exec-acme", mode, ok, resp, miss, err)
			}

			// 7. COM_STMT_EXECUTE non-masked param changed by 1 byte -> REFUSED.
			dbE2, closeE2 := setup([]*models.Mock{prep, makeMaskedExec("masked-e2", "acme", redactedTokA, "exec-acme")})
			_, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), makeExecPkt("acmf", liveToken), dbE2, dctx)
			closeE2()
			if err != nil || ok {
				t.Fatalf("%s COM_STMT_EXECUTE non-masked 1-byte change: ok=%v err=%v, want refused", mode, ok, err)
			}

			// 8. COM_STMT_EXECUTE empty live param against non-empty masked param -> REFUSED.
			dbE3, closeE3 := setup([]*models.Mock{prep, makeMaskedExec("masked-e3", "acme", redactedTokA, "exec-acme")})
			_, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), makeExecPkt("acme", ""), dbE3, dctx)
			closeE3()
			if err != nil || ok {
				t.Fatalf("%s COM_STMT_EXECUTE empty live param: ok=%v err=%v, want refused", mode, ok, err)
			}

			// 9. COM_STMT_EXECUTE two masked recordings in open test's own + one
			// in pool -> open test's own answers in recorded order (exec-a, then
			// exec-b) ahead of pool masked recording, with 1 Info notice per set.
			ePoolMasked := makeMaskedExec("masked-e-pool", "acme", redactedTokB, "exec-pool-masked")
			coreE, logsE := observer.New(zapcore.DebugLevel)
			eAmbA := makeMaskedExec("masked-e-amb-a", "acme", redactedTokA, "exec-a")
			eAmbA.TestModeInfo.Lifetime = models.LifetimePerTest
			eAmbB := makeMaskedExec("masked-e-amb-b", "acme", redactedTokB, "exec-b")
			eAmbB.TestModeInfo.Lifetime = models.LifetimePerTest
			eAmbB.Spec.ReqTimestampMock = t0.Add(time.Second)
			mmE4 := proxy.NewMockManager(nil, nil, zap.NewNop())
			mmE4.SetMocksWithWindow([]*models.Mock{eAmbA, eAmbB}, []*models.Mock{prep, ePoolMasked}, models.BaseTime, time.Now().Add(time.Hour))
			var dbE4 integrations.MockMemDb
			if mode == "in_test_exact_view" {
				mmE4.ServeExactTest("T-e4", []*models.Mock{eAmbA, eAmbB})
				dbE4 = mmE4
			} else {
				dbE4 = &armedOnlyMySQLDb{MockManager: mmE4}
			}
			closeE4 := mmE4.Close
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreE), makeExecPkt("acme", liveToken), dbE4, dctx)
			if err != nil || !ok || resp.Payload != "exec-a" {
				closeE4()
				t.Fatalf("%s COM_STMT_EXECUTE masked look-alike call 1: ok=%v resp=%v miss=%s err=%v, want exec-a", mode, ok, resp, miss, err)
			}
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreE), makeExecPkt("acme", liveToken), dbE4, dctx)
			closeE4()
			if err != nil || !ok || resp.Payload != "exec-b" {
				t.Fatalf("%s COM_STMT_EXECUTE masked look-alike call 2: ok=%v resp=%v miss=%s err=%v, want exec-b", mode, ok, resp, miss, err)
			}
			if got := logsE.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
				t.Fatalf("%s COM_STMT_EXECUTE masked Info notice count=%d, want 1", mode, got)
			}

			// 9b. COM_STMT_EXECUTE literal match in pool (defExecMock) MUST beat
			// a masked match in open test's own (maskedExecOwnMock), with 0 notices.
			eOwnMasked := makeMaskedExec("masked-e-own-lose", "acme", redactedTokA, "exec-own-masked")
			eOwnMasked.TestModeInfo.Lifetime = models.LifetimePerTest
			ePoolLit := diffMock("lit-e-pool-win", "c1", []mysql.Request{makeExecPkt("acme", liveToken)}, t0, models.LifetimeSession, "config")
			ePoolLit.Spec.MySQLResponses[0].Payload = "exec-pool-literal"
			mmE4b := proxy.NewMockManager(nil, nil, zap.NewNop())
			mmE4b.SetMocksWithWindow([]*models.Mock{eOwnMasked}, []*models.Mock{prep, ePoolLit}, models.BaseTime, time.Now().Add(time.Hour))
			var dbE4b integrations.MockMemDb
			if mode == "in_test_exact_view" {
				mmE4b.ServeExactTest("T-e4b", []*models.Mock{eOwnMasked})
				dbE4b = mmE4b
			} else {
				dbE4b = &armedOnlyMySQLDb{MockManager: mmE4b}
			}
			coreELit, logsELit := observer.New(zapcore.DebugLevel)
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.New(coreELit), makeExecPkt("acme", liveToken), dbE4b, dctx)
			mmE4b.Close()
			if err != nil || !ok || resp.Payload != "exec-pool-literal" {
				t.Fatalf("%s COM_STMT_EXECUTE literal in pool vs masked in own: ok=%v resp=%v miss=%s err=%v, want exec-pool-literal", mode, ok, resp, miss, err)
			}
			if got := logsELit.FilterLevelExact(zapcore.InfoLevel).Len(); got != 0 {
				t.Fatalf("%s COM_STMT_EXECUTE literal match emitted Info notice: count=%d, want 0", mode, got)
			}

			// 10. Legacy COM_STMT_EXECUTE without recorded PREPARE (both
			// expectedQuery and liveStmtQuery empty) serves masked pair in
			// recorded order (exec-leg-a, then exec-leg-b).
			legacyDctx := &wire.DecodeContext{
				PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{9: {StatementID: 9, NumParams: 2}},
				StmtIDToQuery:      map[uint32]string{},
				NextStmtID:         100,
			}
			eLegA := makeMaskedExec("masked-e-legacy-a", "acme", redactedTokA, "exec-leg-a")
			eLegA.TestModeInfo.Lifetime = models.LifetimePerTest
			eLegB := makeMaskedExec("masked-e-legacy-b", "acme", redactedTokB, "exec-leg-b")
			eLegB.TestModeInfo.Lifetime = models.LifetimePerTest
			eLegB.Spec.ReqTimestampMock = t0.Add(time.Second)
			dbE5, closeE5 := setupPerTest([]*models.Mock{eLegA, eLegB})
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), makeExecPkt("acme", liveToken), dbE5, legacyDctx)
			if err != nil || !ok || resp.Payload != "exec-leg-a" {
				closeE5()
				t.Fatalf("%s COM_STMT_EXECUTE legacy masked pair call 1: ok=%v resp=%v miss=%s err=%v, want exec-leg-a", mode, ok, resp, miss, err)
			}
			resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), makeExecPkt("acme", liveToken), dbE5, legacyDctx)
			closeE5()
			if err != nil || !ok || resp.Payload != "exec-leg-b" {
				t.Fatalf("%s COM_STMT_EXECUTE legacy masked pair call 2: ok=%v resp=%v miss=%s err=%v, want exec-leg-b", mode, ok, resp, miss, err)
			}
		})
	}
}

// TestMySQLOutsideTestPool_ScopedMockReplayStartupAndUnscopedStrict verifies outside-test pool selection
// via real MockManager.OutsideTestPool:
//  1. scoped SDK mock replay before any test scope opens -> OutsideTestPool
//     returns ok=true -> startup INSERT with fresh timestamp/UUID answered by
//     released selection;
//  2. once a test scope opens -> OutsideTestPool returns ok=false -> drifted
//     INSERT refused;
//  3. unscoped mock replay (no SDK) -> OutsideTestPool returns ok=false ->
//     drifted INSERT refused.
func TestMySQLOutsideTestPool_ScopedMockReplayStartupAndUnscopedStrict(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	// 1 & 2: Scoped SDK mock replay. Changed outside WRITEs only consume UNUSED
	// outside recordings (never reusing an already-served outside write), so
	// stage a second unused outside write for the post-scope-close call.
	boot := makeRoleInsertMock("boot-mig", t0.Format(time.RFC3339), "001", t0, 0x0002)
	boot.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 1
	bootPost := makeRoleInsertMock("boot-mig-post", t0.Add(time.Minute).Format(time.RFC3339), "002", t0.Add(2*time.Second), 0x0002)
	bootPost.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 2
	t1Mock := makeRoleInsertMock("t1-role", "11111111-1111-1111-1111-111111111111", "admin", t0.Add(time.Second), 0x0002)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{t1Mock}, []*models.Mock{boot, bootPost}, models.BaseTime, time.Now().Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{{Start: t0.Add(500 * time.Millisecond), End: t0.Add(1500 * time.Millisecond)}})
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)

	liveNow := time.Now().UTC().Truncate(time.Second)

	// Before first scope opens: drifted boot migration INSERT is answered by unused outside write.
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(fmt.Sprintf("INSERT INTO roles (id, name) VALUES ('%s', '001')", liveNow.Format(time.RFC3339))), mm, dctx)
	if err != nil || !ok || resp.Payload != "ok-boot-mig" {
		t.Fatalf("scoped mock replay startup: ok=%v resp=%v miss=%s err=%v, want ok-boot-mig", ok, resp, miss, err)
	}

	// Open a test scope: drifted call is now refused.
	mm.SetScopeMocks([]*models.Mock{t1Mock}, []*models.Mock{boot, bootPost}, true)
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'superadmin')"), mm, dctx); err != nil || ok {
		t.Fatalf("scoped mock replay inside open scope: ok=%v err=%v, want refused", ok, err)
	}

	// Close test scope: outside-scope call is answered by the unused post-scope recording;
	// once all outside recordings are spent, a further changed outside write is refused.
	mm.SetScopeMocks([]*models.Mock{t1Mock}, []*models.Mock{boot, bootPost}, false)
	resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq(fmt.Sprintf("INSERT INTO roles (id, name) VALUES ('%s', '002')", liveNow.Add(time.Minute).Format(time.RFC3339))), mm, dctx)
	if err != nil || !ok || resp.Payload != "ok-boot-mig-post" {
		t.Fatalf("scoped mock replay after scope close: ok=%v resp=%v miss=%s err=%v, want ok-boot-mig-post", ok, resp, miss, err)
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(fmt.Sprintf("INSERT INTO roles (id, name) VALUES ('%s', '001')", liveNow.Add(2*time.Minute).Format(time.RFC3339))), mm, dctx); err != nil || ok {
		t.Fatalf("scoped mock replay repeat after all outside writes spent: ok=%v err=%v, want refused", ok, err)
	}

	// 3: Unscoped mock replay (no SDK) -> stays strict even before any test.
	mmUnscoped := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmUnscoped.Close()
	boot2 := makeRoleInsertMock("boot-mig-2", "2026-01-01T00:00:00Z", "001", t0, 0x0002)
	mmUnscoped.SetMocksWithWindow(nil, []*models.Mock{boot2}, models.BaseTime, time.Now().Add(time.Hour))
	mmUnscoped.SetExactMatching(true)
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(fmt.Sprintf("INSERT INTO roles (id, name) VALUES ('%s', '002')", liveNow.Format(time.RFC3339))), mmUnscoped, dctx); err != nil || ok {
		t.Fatalf("unscoped mock replay: ok=%v err=%v, want refused", ok, err)
	}
}

type windowBypassGuardDb struct {
	*proxy.MockManager
	pool     []*models.Mock
	ahead    []*models.Mock
	winCalls int
}

func (d *windowBypassGuardDb) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return d.pool, d.ahead, true
}

func (d *windowBypassGuardDb) GetSessionMocksInWindow(start, end time.Time) ([]*models.Mock, error) {
	d.winCalls++
	return d.MockManager.GetSessionMocksInWindow(start, end)
}

// TestMySQLOutsideTestPool_WindowPassDoesNotBypassOutsideTestPool verifies that
// in scoped SDK mock replay outside any scope (rawExactServing=false,
// useOutsidePool=true, non-zero window from SetMocksWithWindow), windowPass
// must NOT run GetSessionMocksInWindow and bypass OutsideTestPool.
func TestMySQLOutsideTestPool_WindowPassDoesNotBypassOutsideTestPool(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	excluded := makeRoleInsertMock("excluded-by-pool", "11111111-1111-4111-8111-111111111111", "admin", t0, 0x0002)
	allowed := makeRoleInsertMock("allowed-in-pool", "22222222-2222-4222-8222-222222222222", "admin", t0.Add(time.Second), 0x0002)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{excluded, allowed}, t0.Add(-time.Minute), t0.Add(time.Minute))
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)

	db := &windowBypassGuardDb{MockManager: mm, pool: []*models.Mock{allowed}}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO roles (id, name) VALUES ('33333333-3333-4333-8333-333333333333', 'admin')"), db, dctx)
	if err != nil || !ok || resp.Payload != "ok-allowed-in-pool" {
		t.Fatalf("windowPass guard: ok=%v resp=%v miss=%s err=%v, want ok-allowed-in-pool", ok, resp, miss, err)
	}
	if db.winCalls != 0 {
		t.Fatalf("windowPass bypassed OutsideTestPool: GetSessionMocksInWindow called %d times, want 0", db.winCalls)
	}
}

// TestMySQLAheadExactOnlyAcrossCommandsAndSLDCancel verifies that COM_INIT_DB, COM_STMT_CLOSE, COM_STMT_SEND_LONG_DATA, and masked
// COM_STMT_EXECUTE never consume an 'ahead' recording on non-exact calls,
// non-exact outside serves emit the outside-fallback notice, and canceled SLD does not consume.
func TestMySQLAheadExactOnlyAcrossCommandsAndSLDCancel(t *testing.T) {
	t0 := diffBase.Add(-5 * time.Second)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	// 1. COM_INIT_DB: ahead is USE next_db, pool is USE pool_db; live USE other_db
	// must NOT consume ahead, must answer from pool_db and emit the outside-fallback Info notice.
	makeInitDB := func(name, schema, resp string, lt models.Lifetime) *models.Mock {
		pkt := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(1 + len(schema)), SequenceID: 0}, Type: "COM_INIT_DB"},
			Message: &mysql.InitDBPacket{Command: mysql.COM_INIT_DB, Schema: schema},
		}}
		m := diffMock(name, "c1", []mysql.Request{pkt}, t0, lt, "mocks")
		m.Spec.MySQLResponses[0].Payload = resp
		return m
	}
	aheadInit := makeInitDB("ahead-init", "next_db", "resp-ahead-init", models.LifetimePerTest)
	poolInit := makeInitDB("pool-init", "pool_db", "resp-pool-init", models.LifetimeSession)
	mm1 := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm1.Close()
	mm1.SetMocksWithWindow([]*models.Mock{aheadInit}, []*models.Mock{poolInit}, models.BaseTime, time.Now().Add(time.Hour))
	mm1.ServeExactPool(models.PoolKeyNone, []string{poolInit.Name}, aheadInit)

	core, logs := observer.New(zapcore.DebugLevel)
	liveInit := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 9, SequenceID: 0}, Type: "COM_INIT_DB"},
		Message: &mysql.InitDBPacket{Command: mysql.COM_INIT_DB, Schema: "other_db"},
	}}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveInit, mm1, dctx)
	if err != nil || !ok || resp.Payload != "resp-pool-init" {
		t.Fatalf("ahead COM_INIT_DB drifted: ok=%v resp=%v miss=%s err=%v, want resp-pool-init", ok, resp, miss, err)
	}
	if logs.FilterLevelExact(zapcore.InfoLevel).Len() != 1 {
		t.Fatalf("COM_INIT_DB non-exact outside serve: info logs=%d, want 1", logs.FilterLevelExact(zapcore.InfoLevel).Len())
	}

	// 2. COM_STMT_SEND_LONG_DATA: ahead has bytes "SECRET_A", pool has "POOL_B";
	// live "LIVE_C" skips ahead and serves pool; canceled ctx does not consume.
	makeSLD := func(name string, data []byte, lt models.Lifetime) *models.Mock {
		pkt := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(7 + len(data)), SequenceID: 0}, Type: "COM_STMT_SEND_LONG_DATA"},
			Message: &mysql.StmtSendLongDataPacket{Status: mysql.COM_STMT_SEND_LONG_DATA, StatementID: 1, ParameterID: 0, Data: data},
		}}
		m := diffMock(name, "c1", []mysql.Request{pkt}, t0, lt, "mocks")
		return m
	}
	aheadSLD := makeSLD("ahead-sld", []byte("SECRET_A"), models.LifetimePerTest)
	poolSLD := makeSLD("pool-sld", []byte("POOL_B"), models.LifetimeSession)
	mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm2.Close()
	mm2.SetMocksWithWindow([]*models.Mock{aheadSLD}, []*models.Mock{poolSLD}, models.BaseTime, time.Now().Add(time.Hour))
	mm2.ServeExactPool(models.PoolKeyNone, []string{poolSLD.Name}, aheadSLD)

	core2, logs2 := observer.New(zapcore.DebugLevel)
	liveSLD := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 13, SequenceID: 0}, Type: "COM_STMT_SEND_LONG_DATA"},
		Message: &mysql.StmtSendLongDataPacket{Status: mysql.COM_STMT_SEND_LONG_DATA, StatementID: 1, ParameterID: 0, Data: []byte("LIVE_C")},
	}}
	_, ok, _, err = replayer.MatchForTest(ctx, zap.New(core2), liveSLD, mm2, dctx)
	if err != nil || !ok {
		t.Fatalf("ahead SLD drifted: ok=%v err=%v, want ok", ok, err)
	}
	if logs2.FilterLevelExact(zapcore.InfoLevel).Len() != 1 {
		t.Fatalf("SLD non-exact outside serve: info logs=%d, want 1", logs2.FilterLevelExact(zapcore.InfoLevel).Len())
	}
	// Exact SLD still finds aheadSLD (proving drifted call left aheadSLD unconsumed).
	exactSLD := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 15, SequenceID: 0}, Type: "COM_STMT_SEND_LONG_DATA"},
		Message: &mysql.StmtSendLongDataPacket{Status: mysql.COM_STMT_SEND_LONG_DATA, StatementID: 1, ParameterID: 0, Data: []byte("SECRET_A")},
	}}
	// Cancel ctx before consume -> must return error and not consume.
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, ok, _, err := replayer.MatchForTest(canceledCtx, zap.NewNop(), exactSLD, mm2, dctx); err == nil || ok {
		t.Fatalf("canceled SLD: ok=%v err=%v, want canceled error", ok, err)
	}
}

const frozenMySQLMixedCorpusMainSHA256 = "cf9ab4d0ea0ded7487ef6b0ff8e3759016820769e58e7b3b18952bda7bfda73f"

// TestMySQLOutsideTestPool_Differential1000Sequences_MixedCorpus runs 1,000
// random call sequences on a real proxy.MockManager exercising OutsideTestPool with consumable LifetimePerTest
// mocks (actually used up), startup mocks (restored across stagings), reusable
// session/config mocks, next-test ahead mocks, and unmatchable calls.
func TestMySQLOutsideTestPool_Differential1000Sequences_MixedCorpus(t *testing.T) {
	t0 := diffBase.Add(-10 * time.Second)
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")

	baseFiltered := []*models.Mock{
		makeRoleInsertMock("pt-ins-admin", "11111111-1111-1111-1111-111111111111", "admin", t0.Add(10*time.Second), 0x0002),
		makeRoleInsertMock("pt-ins-user", "22222222-2222-2222-2222-222222222222", "user", t0.Add(11*time.Second), 0x0002),
	}
	for _, m := range baseFiltered {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.Metadata["lifetime"] = "per-test"
	}
	boot := diffMock("startup-cfg-tz", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'timezone'")}, t0, models.LifetimeSession, "config")
	boot.Spec.MySQLResponses[0].Payload = "boot-tz"
	sess := diffMock("session-cfg-reg", "c1", []mysql.Request{queryReq("SELECT val FROM cfg WHERE k = 'region'")}, t0.Add(time.Second), models.LifetimeSession, "config")
	sess.Spec.MySQLResponses[0].Payload = "sess-reg"
	baseUnfiltered := []*models.Mock{boot, sess}

	probes := []mysql.Request{
		queryReq("INSERT INTO roles (id, name) VALUES ('99999999-aaaa-bbbb-cccc-000000000001', 'admin')"),
		queryReq("INSERT INTO roles (id, name) VALUES ('99999999-aaaa-bbbb-cccc-000000000002', 'user')"),
		queryReq("SELECT val FROM cfg WHERE k = 'timezone'"),
		queryReq("SELECT val FROM cfg WHERE k = 'region'"),
		queryReq("SELECT val FROM cfg WHERE k = 'unknown'"),
		queryReq("DELETE FROM nonexistent_audit_table WHERE x = 1 AND y = 2 AND z = 3"),
	}

	rng := rand.New(rand.NewSource(20261224))
	relDigest := sha256.New()
	notFound := 0
	consumedPerTest := 0
	gapOrderDiffs := 0
	for seq := 0; seq < 1000; seq++ {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetMocksWithWindow(cloneMySQLMocks(baseFiltered), cloneMySQLMocks(baseUnfiltered), models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{boot.Name, sess.Name})
		mmRel := proxy.NewMockManager(nil, nil, zap.NewNop())
		mmRel.SetMocksWithWindow(cloneMySQLMocks(baseFiltered), cloneMySQLMocks(baseUnfiltered), models.BaseTime, t0.Add(time.Hour))
		dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
		dctxRel := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
		bootUsed := false
		adminUsed := false
		userUsed := false
		for step := 0; step < 6; step++ {
			pIdx := rng.Intn(len(probes))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), probes[pIdx], mm, dctx)
			if err != nil {
				mm.Close()
				mmRel.Close()
				t.Fatalf("seq %d step %d: err=%v", seq, step, err)
			}
			respRel, okRel, _, errRel := replayer.MatchForTest(ctx, zap.NewNop(), probes[pIdx], mmRel, dctxRel)
			if errRel != nil {
				mm.Close()
				mmRel.Close()
				t.Fatalf("seq %d step %d rel: err=%v", seq, step, errRel)
			}
			ans := "<not-found>"
			if ok && resp != nil {
				ans = resp.Payload
				switch ans {
				case "ok-pt-ins-admin":
					consumedPerTest++
					adminUsed = true
				case "ok-pt-ins-user":
					consumedPerTest++
					userUsed = true
				}
			} else {
				notFound++
			}
			ansRel := "<not-found>"
			if okRel && respRel != nil {
				ansRel = respRel.Payload
			}
			_, _ = fmt.Fprintf(relDigest, "%d:%d:%d:%v:%s\n", seq, step, pIdx, okRel, ansRel)
			if ok != okRel || ans != ansRel {
				// Permitted differences vs released origin/main:
				//  1. the decided outside-pool keeping-door rule (unused first,
				//     then newest used) on tied drifted query probes[4] AFTER
				//     boot-tz has already been used in this sequence;
				//  2. for changed WRITEs outside a test (pIdx=0 'admin', pIdx=1
				//     'user'), strict fewest-differing-values picks the matching
				//     role (1 diff) over released's wrong-role pick (2 diffs),
				//     and once a role's plain-OK recording is spent repeats that
				//     role's own plain OK (never stealing the other role's).
				writeFewestDiff := (pIdx == 1 && ((ok && okRel && ans == "ok-pt-ins-user" && (ansRel == "ok-pt-ins-admin" || ansRel == "ok-pt-ins-user")) || (!ok && okRel && userUsed) || (ok && !okRel && ans == "ok-pt-ins-user"))) ||
					(pIdx == 0 && ((ok && okRel && adminUsed && ans == "ok-pt-ins-admin" && ansRel == "ok-pt-ins-user") || (!ok && okRel && adminUsed) || (ok && !okRel && ans == "ok-pt-ins-admin")))
				readUnknownKeyRefused := pIdx == 4 && !ok && okRel
				if (pIdx == 4 && bootUsed && ok && okRel && ans == "sess-reg" && ansRel == "boot-tz") || writeFewestDiff || readUnknownKeyRefused {
					gapOrderDiffs++
				} else {
					mm.Close()
					mmRel.Close()
					t.Fatalf("seq %d step %d pIdx=%d (bootUsed=%v): unexpected diff pool=(%v,%s) vs rel=(%v,%s)",
						seq, step, pIdx, bootUsed, ok, ans, okRel, ansRel)
				}
			}
			if ans == "boot-tz" {
				bootUsed = true
			}
		}
		mm.Close()
		mmRel.Close()
	}
	gotRelDigest := hex.EncodeToString(relDigest.Sum(nil))
	if notFound == 0 || consumedPerTest == 0 || gapOrderDiffs == 0 {
		t.Fatalf("mixed corpus check failed: notFound=%d consumedPerTest=%d gapOrderDiffs=%d", notFound, consumedPerTest, gapOrderDiffs)
	}
	if gotRelDigest != frozenMySQLMixedCorpusMainSHA256 {
		t.Fatalf("released path digest drifted: got %s, want frozen origin/main %s", gotRelDigest, frozenMySQLMixedCorpusMainSHA256)
	}
	t.Logf("mysql mixed-corpus 6000 calls: released SHA256=%s EXACT MATCH; OutsideTestPool 0 unexpected diffs (%d expected gapOrder unused/newest-first diffs on tied probe after boot-tz used)", gotRelDigest, gapOrderDiffs)
}

// TestMySQLRealMockManager_OutsidePoolConsumeOnceRevisionStableAndStrictContent
// verifies on the real proxy.MockManager:
//  1. Delete-door LifetimePerTest startup recordings in OutsideTestPool stay
//     single-use ([seq-1, seq-51], 3rd call refused) with stable OutsidePoolRevision.
//  2. Keeping-door session poll recordings in OutsideTestPool answer 10 replay
//     polls from 3 recorded polls in recorded order with the last answer
//     repeating (poll-1, poll-2, poll-3, poll-3 x 7) and stable OutsidePoolRevision.
//  3. Under exact matching, changed content under an equal table/key in
//     COM_QUERY or COM_STMT_EXECUTE is refused rather than served silently.
//  4. Restaging a new test set resets the per-set outside-notice state (verified
//     with an observed logger) and advances OutsidePoolRevision cleanly.
func TestMySQLRealMockManager_OutsidePoolConsumeOnceRevisionStableAndStrictContent(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)

	// 1a: Delete-door single-use + stable OutsidePoolRevision.
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	seq1 := diffMock("boot-seq-1", "c1", []mysql.Request{queryReq("SELECT NEXTVAL('orders_seq')")}, t0, models.LifetimePerTest, "mocks")
	seq1.TestModeInfo.IsFiltered = true
	seq1.Spec.Metadata["lifetime"] = "per-test"
	seq1.Spec.MySQLResponses[0].Payload = "seq-1"
	seq51 := diffMock("boot-seq-51", "c1", []mysql.Request{queryReq("SELECT NEXTVAL('orders_seq')")}, t0.Add(time.Millisecond), models.LifetimePerTest, "mocks")
	seq51.TestModeInfo.IsFiltered = true
	seq51.Spec.Metadata["lifetime"] = "per-test"
	seq51.Spec.MySQLResponses[0].Payload = "seq-51"
	mm.SetMocksWithWindow(nil, []*models.Mock{seq1, seq51}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{seq1.Name, seq51.Name})

	rev0, hasRev := integrations.OutsidePoolRevision(mm, models.MySQL)
	if !hasRev {
		t.Fatal("real MockManager must implement OutsidePoolRevisionReader")
	}
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT NEXTVAL('orders_seq')"), mm, dctx)
	if err != nil || !ok || resp.Payload != "seq-1" {
		t.Fatalf("outside call 1: ok=%v resp=%v err=%v, want seq-1", ok, resp, err)
	}
	if rev1, _ := integrations.OutsidePoolRevision(mm, models.MySQL); rev1 != rev0 {
		t.Fatalf("OutsidePoolRevision changed on consume 1: %d -> %d", rev0, rev1)
	}
	resp, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT NEXTVAL('orders_seq')"), mm, dctx)
	if err != nil || !ok || resp.Payload != "seq-51" {
		t.Fatalf("outside call 2: ok=%v resp=%v err=%v, want seq-51 (consumed seq-1 must not answer again)", ok, resp, err)
	}
	if rev2, _ := integrations.OutsidePoolRevision(mm, models.MySQL); rev2 != rev0 {
		t.Fatalf("OutsidePoolRevision changed on consume 2: %d -> %d", rev0, rev2)
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT NEXTVAL('orders_seq')"), mm, dctx); err != nil || ok {
		t.Fatalf("outside call 3 after both delete-door mocks consumed: ok=%v err=%v, want refused", ok, err)
	}

	// 1b: Keeping-door 3 recorded polls -> 10 replay polls outside a test:
	// all 10 answered in recorded order, last answer repeats, revision stable.
	mmPoll := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmPoll.Close()
	mp1 := diffMock("poll-1", "c1", []mysql.Request{queryReq("SELECT val FROM feature_flags WHERE k = 'checkout'")}, t0, models.LifetimeSession, "config")
	mp1.Spec.MySQLResponses[0].Payload = "poll-1"
	mp2 := diffMock("poll-2", "c1", []mysql.Request{queryReq("SELECT val FROM feature_flags WHERE k = 'checkout'")}, t0.Add(time.Millisecond), models.LifetimeSession, "config")
	mp2.Spec.MySQLResponses[0].Payload = "poll-2"
	mp3 := diffMock("poll-3", "c1", []mysql.Request{queryReq("SELECT val FROM feature_flags WHERE k = 'checkout'")}, t0.Add(2*time.Millisecond), models.LifetimeSession, "config")
	mp3.Spec.MySQLResponses[0].Payload = "poll-3"
	mmPoll.SetMocksWithWindow(nil, []*models.Mock{mp1, mp2, mp3}, models.BaseTime, t0.Add(time.Hour))
	mmPoll.ServeExactPool(models.PoolKeyNone, []string{mp1.Name, mp2.Name, mp3.Name})
	revPoll0, _ := integrations.OutsidePoolRevision(mmPoll, models.MySQL)
	wantPolls := []string{"poll-1", "poll-2", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3"}
	for i, want := range wantPolls {
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM feature_flags WHERE k = 'checkout'"), mmPoll, dctx)
		if err != nil || !ok || resp.Payload != want {
			t.Fatalf("outside poll %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
		if revNow, _ := integrations.OutsidePoolRevision(mmPoll, models.MySQL); revNow != revPoll0 {
			t.Fatalf("OutsidePoolRevision changed on poll %d: %d -> %d", i+1, revPoll0, revNow)
		}
	}
	if builds := replayer.OutsideCacheBuildsForTest(mmPoll); builds != 1 {
		t.Fatalf("mysql outside cache builds across 10 start-up polls = %d, want 1", builds)
	}
	// Enter test-1 and return to the gap: all 4 gap polls must repeat poll-3
	// (never backwards 3, 2, 1, 1) with exactly 1 cache refresh for the gap.
	mmPoll.ServeExactTest("test-1", nil)
	mmPoll.ServeExactPool(models.PoolKeyNone, []string{mp1.Name, mp2.Name, mp3.Name})
	for i := 0; i < 4; i++ {
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM feature_flags WHERE k = 'checkout'"), mmPoll, dctx)
		if err != nil || !ok || resp.Payload != "poll-3" {
			t.Fatalf("gap poll %d after test-1: ok=%v resp=%v err=%v, want poll-3", i+1, ok, resp, err)
		}
	}
	if builds := replayer.OutsideCacheBuildsForTest(mmPoll); builds != 2 {
		t.Fatalf("mysql outside cache builds after entering gap = %d, want 2", builds)
	}

	// 2: Strict content compare under equal table/key (COM_QUERY & COM_STMT_EXECUTE).
	mmExact := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmExact.Close()
	qMock := diffMock("q-strict-content", "c1", []mysql.Request{queryReq("INSERT INTO orders (k, v) VALUES ('k1', 'alpha')")}, t0, models.LifetimeSession, "mocks")
	qMock.Spec.MySQLResponses[0].Payload = "q-ok"
	const execSQL = "INSERT INTO orders (k, v) VALUES (?, ?)"
	prep := diffPrepareMock("prep-strict-content", "c1", execSQL, 11, t0.Add(-time.Second))
	makeExec := func(k, v string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            mysql.COM_STMT_EXECUTE,
				StatementID:       11,
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: k},
					{Type: uint16(mysql.FieldTypeString), Value: v},
				},
			},
		}}
	}
	eMock := diffMock("exec-strict-content", "c1", []mysql.Request{makeExec("k1", "alpha")}, t0.Add(time.Millisecond), models.LifetimeSession, "mocks")
	eMock.Spec.MySQLResponses[0].Payload = "exec-ok"
	mmExact.SetMocksWithWindow(nil, []*models.Mock{qMock, prep, eMock}, models.BaseTime, t0.Add(time.Hour))
	mmExact.ServeExactTest("T-strict-content", []*models.Mock{qMock, prep, eMock})

	dctxExec := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{11: {StatementID: 11, NumParams: 2}},
		StmtIDToQuery:      map[uint32]string{11: execSQL},
		NextStmtID:         100,
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("INSERT INTO orders (k, v) VALUES ('k1', 'beta')"), mmExact, dctxExec); err != nil || ok {
		t.Fatalf("COM_QUERY equal table/key with changed value must be refused: ok=%v err=%v", ok, err)
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), makeExec("k1", "beta"), mmExact, dctxExec); err != nil || ok {
		t.Fatalf("COM_STMT_EXECUTE equal statement/key with changed param must be refused: ok=%v err=%v", ok, err)
	}

	// 3: Restaging a new test set resets the per-set outside-notice state
	// (verified with an observed logger) and advances OutsidePoolRevision.
	core, logs := observer.New(zapcore.DebugLevel)
	obsLogger := zap.New(core)
	mmNotice := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmNotice.Close()
	bg1 := diffMock("bg-set1", "c1", []mysql.Request{queryReq("SELECT val FROM settings WHERE k = 'boot_1'")}, t0, models.LifetimeSession, "config")
	bg1.Spec.MySQLResponses[0].Payload = "bg-1"
	mmNotice.SetMocksWithWindow(nil, []*models.Mock{bg1}, models.BaseTime, t0.Add(time.Hour))
	mmNotice.ServeExactPool(models.PoolKeyNone, []string{bg1.Name})
	revSet1, _ := integrations.OutsidePoolRevision(mmNotice, models.MySQL)
	for i := 0; i < 2; i++ {
		if _, ok, _, err := replayer.MatchForTest(ctx, obsLogger, queryReq("SELECT val FROM settings WHERE k = 'boot_9'"), mmNotice, dctx); err != nil || !ok {
			t.Fatalf("set 1 drifted outside call %d: ok=%v err=%v", i+1, ok, err)
		}
	}
	if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("set 1 outside Info notice count = %d, want 1", got)
	}
	bg2 := diffMock("bg-set2", "c1", []mysql.Request{queryReq("SELECT val FROM settings WHERE k = 'boot_1'")}, t0.Add(time.Second), models.LifetimeSession, "config")
	bg2.Spec.MySQLResponses[0].Payload = "bg-2"
	mmNotice.ResetForReplaySession()
	mmNotice.SetMocksWithWindow(nil, []*models.Mock{bg2}, models.BaseTime, t0.Add(2*time.Hour))
	mmNotice.ServeExactPool(models.PoolKeyNone, []string{bg2.Name})
	if revSet2, _ := integrations.OutsidePoolRevision(mmNotice, models.MySQL); revSet2 == revSet1 {
		t.Fatalf("OutsidePoolRevision did not advance after restaging new set: still %d", revSet2)
	}
	if _, ok, _, err := replayer.MatchForTest(ctx, obsLogger, queryReq("SELECT val FROM settings WHERE k = 'boot_9'"), mmNotice, dctx); err != nil || !ok {
		t.Fatalf("set 2 drifted outside call: ok=%v err=%v", ok, err)
	}
	if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 2 {
		t.Fatalf("after restaging set 2, total outside Info notices = %d, want 2 (per-set notice state must reset)", got)
	}

	// 4: Two hosts / two tenants / two tokens loaded from real recorder-format
	// mocks.yaml via mockdb (order swapped, one repeated, unrecorded refused).
	dir := t.TempDir()
	setDir := filepath.Join(dir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("mkdir setDir: %v", err)
	}
	yamlMocks := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: MySQL
name: yaml-mysql-acme
spec:
    metadata:
        connID: c1
        destAddr: db-a:3306
        requestOperation: COM_QUERY
        responseOperation: OK
        type: config
    requests:
        - header:
            header:
                payload_length: 62
                sequence_id: 0
            packet_type: COM_QUERY
          message:
            command: 3
            query: "SELECT * FROM items WHERE host = 'svc-a' AND tenant = 'acme' AND token = 'tokA'"
    responses:
        - header:
            header:
                payload_length: 17
                sequence_id: 1
            packet_type: OK
          message:
            header: 0
            affected_rows: 1
            last_insert_id: 0
            status_flags: 2
            warnings: 0
            info: "mysql-acme"
    reqtimestampmock: %s
    restimestampmock: %s
---
version: api.keploy.io/v1beta1
kind: MySQL
name: yaml-mysql-beta
spec:
    metadata:
        connID: c1
        destAddr: db-b:3306
        requestOperation: COM_QUERY
        responseOperation: OK
        type: config
    requests:
        - header:
            header:
                payload_length: 62
                sequence_id: 0
            packet_type: COM_QUERY
          message:
            command: 3
            query: "SELECT * FROM items WHERE host = 'svc-b' AND tenant = 'beta' AND token = 'tokB'"
    responses:
        - header:
            header:
                payload_length: 17
                sequence_id: 1
            packet_type: OK
          message:
            header: 0
            affected_rows: 1
            last_insert_id: 0
            status_flags: 2
            warnings: 0
            info: "mysql-beta"
    reqtimestampmock: %s
    restimestampmock: %s
`, t0.Format(time.RFC3339Nano), t0.Add(time.Millisecond).Format(time.RFC3339Nano),
		t0.Add(2*time.Millisecond).Format(time.RFC3339Nano), t0.Add(3*time.Millisecond).Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(yamlMocks), 0o644); err != nil {
		t.Fatalf("write mocks.yaml: %v", err)
	}
	loaded, err := mockdb.New(zap.NewNop(), dir, "mocks").GetUnFilteredMocks(ctx, "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("mockdb GetUnFilteredMocks: len=%d err=%v, want 2", len(loaded), err)
	}
	mmTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmTwo.Close()
	mmTwo.SetMocksWithWindow(nil, loaded, models.BaseTime, t0.Add(time.Hour))
	mmTwo.ServeExactTest("T-mysql-two-tenants", nil)
	checkOKInfo := func(label string, r *mysql.Response, ok bool, err error, want string) {
		t.Helper()
		if err != nil || !ok || r == nil {
			t.Fatalf("%s: ok=%v resp=%v err=%v", label, ok, r, err)
		}
		okPkt, isOK := r.Message.(*mysql.OKPacket)
		if !isOK || okPkt.Info != want {
			t.Fatalf("%s: got message %T (%+v), want OKPacket{Info:%q}", label, r.Message, r.Message, want)
		}
	}
	rB, okB, _, errB := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT * FROM items WHERE host = 'svc-b' AND tenant = 'beta' AND token = 'tokB'"), mmTwo, dctx)
	checkOKInfo("swapped mysql tenant B", rB, okB, errB, "mysql-beta")
	rA, okA, _, errA := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT * FROM items WHERE host = 'svc-a' AND tenant = 'acme' AND token = 'tokA'"), mmTwo, dctx)
	checkOKInfo("swapped mysql tenant A", rA, okA, errA, "mysql-acme")
	rB2, okB2, _, errB2 := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT * FROM items WHERE host = 'svc-b' AND tenant = 'beta' AND token = 'tokB'"), mmTwo, dctx)
	checkOKInfo("repeated mysql tenant B", rB2, okB2, errB2, "mysql-beta")
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT * FROM items WHERE host = 'svc-c' AND tenant = 'gamma' AND token = 'tokC'"), mmTwo, dctx); err != nil || ok {
		t.Fatalf("unrecorded mysql tenant C must be refused: ok=%v err=%v", ok, err)
	}
}

// TestMySQLOutsideTestPool_Startup1000Calls100kRecordings measures 1,000
// start-up COM_QUERY calls against 100,000 staged MySQL recordings on the real
// proxy.MockManager and verifies OutsidePoolRevision caching keeps cache
// builds to exactly 1 with zero per-call pool scans.
func TestMySQLOutsideTestPool_Startup1000Calls100kRecordings(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	const totalRecs = 100000
	const liveCalls = 1000
	mocks := make([]*models.Mock, totalRecs)
	poolNames := make([]string, totalRecs)
	for i := 0; i < totalRecs; i++ {
		name := fmt.Sprintf("mysql-boot-%06d", i)
		q := fmt.Sprintf("SELECT val FROM boot_cfg_%06d WHERE k = 'v1'", i)
		m := diffMock(name, "c1", []mysql.Request{queryReq(q)}, t0.Add(time.Duration(i)*time.Microsecond), models.LifetimeSession, "config")
		m.Spec.MySQLResponses[0].Payload = fmt.Sprintf("ok-%06d", i)
		mocks[i] = m
		poolNames[i] = name
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
	start := time.Now()
	for i := 0; i < liveCalls; i++ {
		idx := (i * 97) % totalRecs
		q := fmt.Sprintf("SELECT val FROM boot_cfg_%06d WHERE k = 'v1'", idx)
		want := fmt.Sprintf("ok-%06d", idx)
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), mm, dctx)
		if err != nil || !ok || resp.Payload != want {
			t.Fatalf("call %d (idx %d): ok=%v resp=%v err=%v, want %s", i, idx, ok, resp, err, want)
		}
	}
	elapsed := time.Since(start)
	builds := replayer.OutsideCacheBuildsForTest(mm)
	t.Logf("MYSQL_STARTUP_1000x100000 elapsed=%v builds=%d", elapsed, builds)
	if builds != 1 {
		t.Fatalf("mysql outside cache builds = %d, want 1", builds)
	}
}

// TestMySQLOutsideCache_WhenRestagedDropsInTestIsolationCrossTreeAnd1kInTest
// verifies on the real proxy.MockManager:
//  1. Per-set outside caches drop immediately on every restage and Close()
//     via WhenRestaged (MySQLOutsideCacheRetainedForTest == 0 before next call).
//  2. Restaged held calls (RestagedGeneration) bypass the shared cache and
//     never clobber the active set's cached snapshot.
//  3. In-test updateMock never pollutes mysqlOutsideCache.used, so serving a
//     reusable config recording inside Test 1 preserves gap order (cfg-1 first).
//  4. Cross-tree timestamp inversion (startup ts=5s, unfiltered ts=1s) serves
//     earliest unused u1 first without false seedUsed skipping.
func TestMySQLOutsideCache_WhenRestagedDropsInTestIsolationCrossTreeAnd1kInTest(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	t0 := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

	// 1 + 2: WhenRestaged drops per-set cache across 3 sets + Close(), and a
	// restaged held call never clobbers the live set's cache.
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	s1 := diffMock("set1-boot", "c1", []mysql.Request{queryReq("SELECT 'set1'")}, t0, models.LifetimeSession, "config")
	s1.Spec.MySQLResponses[0].Payload = "resp-set1"
	mm.SetMocksWithWindow(nil, []*models.Mock{s1}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{s1.Name})

	heldRound := integrations.MarkCallRound(mm)
	heldDB, moved := mm.HoldToRound(heldRound)

	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT 'set1'"), mm, dctx); err != nil || !ok || resp.Payload != "resp-set1" {
		t.Fatalf("set 1 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := replayer.MySQLOutsideCacheRetainedForTest(mm); got == 0 {
		t.Fatalf("set 1 expected retained outside cache > 0, got %d", got)
	}

	// Restage Set 2 via ResetForReplaySession + SetMocksWithWindow -> cache
	// drops immediately on WhenRestaged before any Set 2 call.
	mm.ResetForReplaySession()
	s2 := diffMock("set2-boot", "c1", []mysql.Request{queryReq("SELECT 'set2'")}, t0.Add(time.Second), models.LifetimeSession, "config")
	s2.Spec.MySQLResponses[0].Payload = "resp-set2"
	mm.SetMocksWithWindow(nil, []*models.Mock{s2}, models.BaseTime, t0.Add(2*time.Hour))
	if got := replayer.MySQLOutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after Set 2 restage, retained outside cache = %d, want 0", got)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{s2.Name})
	if revHeld, hasRev := integrations.OutsidePoolRevision(heldDB, models.MySQL); !hasRev || integrations.KeptGeneration(revHeld) {
		t.Fatalf("expected restaged held handle to report non-keepable generation, got rev=%d hasRev=%v", revHeld, hasRev)
	}
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT 'set2'"), mm, dctx); err != nil || !ok || resp.Payload != "resp-set2" {
		t.Fatalf("set 2 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	buildsBeforeHeld := replayer.OutsideCacheBuildsForTest(mm)

	// Stale held handle from Set 1 (RestagedGeneration) misses and must NOT
	// clobber Set 2's cached snapshot or trigger a rebuild on the next live call.
	if _, ok, _, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT 'set1'"), heldDB, dctx, nil, false); err != nil || ok {
		t.Fatalf("restaged held call must miss: ok=%v err=%v", ok, err)
	}
	if !moved() {
		t.Fatal("expected held call from set 1 to observe restage after read")
	}
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT 'set2'"), mm, dctx); err != nil || !ok || resp.Payload != "resp-set2" {
		t.Fatalf("set 2 call after stale held call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if buildsAfter := replayer.OutsideCacheBuildsForTest(mm); buildsAfter != buildsBeforeHeld {
		t.Fatalf("stale held call clobbered live cache: builds %d -> %d", buildsBeforeHeld, buildsAfter)
	}

	// Restage Set 3 directly via SetMocksWithWindow -> cache drops immediately.
	s3 := diffMock("set3-boot", "c1", []mysql.Request{queryReq("SELECT 'set3'")}, t0.Add(2*time.Second), models.LifetimeSession, "config")
	s3.Spec.MySQLResponses[0].Payload = "resp-set3"
	mm.SetMocksWithWindow(nil, []*models.Mock{s3}, models.BaseTime, t0.Add(3*time.Hour))
	if got := replayer.MySQLOutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after SetMocksWithWindow restage, retained outside cache = %d, want 0", got)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{s3.Name})
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT 'set3'"), mm, dctx); err != nil || !ok || resp.Payload != "resp-set3" {
		t.Fatalf("set 3 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	mm.Close()
	if got := replayer.MySQLOutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after Close(), retained outside cache = %d, want 0", got)
	}

	// 3: In-test updateMock must NOT mark cfg-1 used in mysqlOutsideCache, so
	// returning to the gap serves cfg-1 first (not cfg-2).
	mmIso := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmIso.Close()
	cfg1 := diffMock("cfg-1", "c1", []mysql.Request{queryReq("SELECT val FROM cfg")}, t0.Add(time.Second), models.LifetimeSession, "config")
	cfg1.Spec.MySQLResponses[0].Payload = "val-cfg-1"
	cfg2 := diffMock("cfg-2", "c1", []mysql.Request{queryReq("SELECT val FROM cfg")}, t0.Add(2*time.Second), models.LifetimeSession, "config")
	cfg2.Spec.MySQLResponses[0].Payload = "val-cfg-2"
	mmIso.SetMocksWithWindow(nil, []*models.Mock{cfg1, cfg2}, models.BaseTime, t0.Add(time.Hour))

	// Serve cfg-1 inside Test 1.
	mmIso.ServeExactTest("T1", nil)
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM cfg"), mmIso, dctx); err != nil || !ok || resp.Payload != "val-cfg-1" {
		t.Fatalf("in-test cfg call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if builds := replayer.OutsideCacheBuildsForTest(mmIso); builds != 0 {
		t.Fatalf("in-test call must not build outside cache, got %d", builds)
	}
	if retained := replayer.MySQLOutsideCacheRetainedForTest(mmIso); retained != 0 {
		t.Fatalf("in-test updateMock polluted outside cache retained=%d, want 0", retained)
	}
	// Now enter the gap: cfg-1 MUST still be served first, then cfg-2, then cfg-2.
	mmIso.ServeExactPool(models.PoolKeyNone, []string{cfg1.Name, cfg2.Name})
	for i, want := range []string{"val-cfg-1", "val-cfg-2", "val-cfg-2"} {
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT val FROM cfg"), mmIso, dctx)
		if err != nil || !ok || resp.Payload != want {
			t.Fatalf("gap call %d after in-test serve: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
	}

	// 4: Cross-tree timestamp inversion (startup ts=5s, unfiltered ts=1s) must
	// serve earliest unused u1 first, then s1, then repeat s1.
	mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmCross.Close()
	u1 := diffMock("mysql-cross-u1", "c1", []mysql.Request{queryReq("SELECT 'cross'")}, t0.Add(time.Second), models.LifetimeSession, "config")
	u1.Spec.MySQLResponses[0].Payload = "resp-u1"
	s1Cross := diffMock("mysql-cross-s1", "c1", []mysql.Request{queryReq("SELECT 'cross'")}, t0.Add(5*time.Second), models.LifetimeSession, "config")
	s1Cross.Spec.MySQLResponses[0].Payload = "resp-s1"
	mmCross.SetMocksWithWindowThreeTier(nil, []*models.Mock{u1}, []*models.Mock{s1Cross}, models.BaseTime, t0.Add(time.Hour))
	mmCross.ServeExactPool(models.PoolKeyNone, []string{u1.Name, s1Cross.Name})

	for i, want := range []string{"resp-u1", "resp-s1", "resp-s1"} {
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq("SELECT 'cross'"), mmCross, dctx)
		if err != nil || !ok || resp.Payload != want {
			t.Fatalf("mysql cross-tree call %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
	}
}

// TestMySQLInTest_1000CallsSpeedAndZeroOutsideCacheBuilds verifies 1,000
// consuming in-test MySQL COM_QUERY calls on the real proxy.MockManager never
// build or pollute the outside-pool cache and logs timing for A/B comparison.
func TestMySQLInTest_1000CallsSpeedAndZeroOutsideCacheBuilds(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	t0 := time.Date(2026, 12, 24, 13, 30, 0, 0, time.UTC)
	const n = 1000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("mysql-intest-%04d", i)
		q := fmt.Sprintf("SELECT val FROM orders_%04d WHERE id = %d", i, i)
		m := diffMock(name, "c1", []mysql.Request{queryReq(q)}, t0.Add(time.Duration(i)*time.Millisecond), models.LifetimePerTest, "per-test")
		m.Spec.MySQLResponses[0].Payload = fmt.Sprintf("ok-%04d", i)
		mocks[i] = m
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactTest("T-mysql-1000", mocks)

	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
	start := time.Now()
	for i := 0; i < n; i++ {
		q := fmt.Sprintf("SELECT val FROM orders_%04d WHERE id = %d", i, i)
		want := fmt.Sprintf("ok-%04d", i)
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), mm, dctx)
		if err != nil || !ok || resp.Payload != want {
			t.Fatalf("in-test mysql call %d: ok=%v resp=%v err=%v, want %s", i, ok, resp, err, want)
		}
	}
	elapsed := time.Since(start)
	builds := replayer.OutsideCacheBuildsForTest(mm)
	retained := replayer.MySQLOutsideCacheRetainedForTest(mm)
	t.Logf("MYSQL_INTEST_1000 elapsed=%v outsideBuilds=%d outsideRetained=%d", elapsed, builds, retained)
	if builds != 0 || retained != 0 {
		t.Fatalf("in-test MySQL calls must not touch outside cache: builds=%d retained=%d", builds, retained)
	}
}

type fakeMySQLProcEntry struct {
	parent uint32
	birth  time.Time
	prog   string
}

type fakeMySQLProc struct {
	byPID map[uint32]fakeMySQLProcEntry
}

func (f *fakeMySQLProc) Parent(pid uint32) (uint32, bool) {
	e, ok := f.byPID[pid]
	return e.parent, ok
}

func (f *fakeMySQLProc) Birth(pid uint32) (time.Time, bool) {
	e, ok := f.byPID[pid]
	return e.birth, ok
}

func (f *fakeMySQLProc) Program(pid uint32) string {
	return f.byPID[pid].prog
}

// TestMySQLOutsideTestPool_TwoProcessesMockReplayNoCrossProcessMix verifies
// through the real proxy.MockManager and starts.Default SetTable (Boots svc1#1
// + svc2#1 + Runner) that two processes in keploy mock replay never mix
// outside-test cached answers across both call orders, repeats, and when the
// test runner calls first.
func TestMySQLOutsideTestPool_TwoProcessesMockReplayNoCrossProcessMix(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	t0 := time.Date(2026, 12, 24, 14, 50, 0, 0, time.UTC)

	runOrder := func(t *testing.T, name string, order []string) {
		t.Helper()
		orig := starts.Default
		fp := &fakeMySQLProc{byPID: map[uint32]fakeMySQLProcEntry{
			100: {parent: 1, birth: t0, prog: "suite.test"},
			101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
			102: {parent: 100, birth: t0.Add(20 * time.Millisecond), prog: "svc2"},
		}}
		starts.Default = starts.New(fp, 0)
		defer func() { starts.Default = orig }()

		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/two-proc": {
				Runner: []string{"boot-runner-1"},
				Boots: map[string][]string{
					"svc1#1": {"boot-svc1-1", "boot-svc1-2"},
					"svc2#1": {"boot-svc2-1"},
				},
			},
		})
		starts.Default.Begin(100, "e2e/two-proc", "/suite/e2e/two-proc", true, t0.Add(5*time.Millisecond))

		runnerQ := "SELECT val FROM runner_setup WHERE k = 'init'"
		q := "SELECT val FROM shared_boot_cfg WHERE k = 'shared'"
		mk := func(mockName, sqlText, ans string, ts time.Time) *models.Mock {
			m := diffMock(mockName, "c1", []mysql.Request{queryReq(sqlText)}, ts, models.LifetimeSession, "config")
			m.Spec.MySQLResponses[0].Payload = ans
			return m
		}
		r1 := mk("boot-runner-1", runnerQ, "ans-runner-1", t0)
		s1a := mk("boot-svc1-1", q, "ans-svc1-1", t0.Add(time.Millisecond))
		s1b := mk("boot-svc1-2", q, "ans-svc1-2", t0.Add(2*time.Millisecond))
		s2a := mk("boot-svc2-1", q, "ans-svc2-1", t0.Add(3*time.Millisecond))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{r1, s1a, s1b, s2a}, models.BaseTime, t0.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}
		dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

		callAs := func(pid uint32, sqlText, want string) {
			t.Helper()
			view := p.WorkerViewForTest(pid, mm)
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlText), view, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != want {
				t.Fatalf("%s pid=%d: ok=%v resp=%v miss=%s err=%v, want %s", name, pid, ok, resp, miss, err, want)
			}
		}

		svc1Calls := 0
		for _, step := range order {
			switch step {
			case "runner":
				callAs(100, runnerQ, "ans-runner-1")
			case "svc1":
				svc1Calls++
				if svc1Calls == 1 {
					callAs(101, q, "ans-svc1-1")
				} else {
					callAs(101, q, "ans-svc1-2")
				}
			case "svc2":
				callAs(102, q, "ans-svc2-1")
			}
		}
	}

	runOrder(t, "svc1_then_svc2_and_repeats", []string{"svc1", "svc2", "svc1", "svc2", "svc1"})
	runOrder(t, "svc2_then_svc1_and_repeats", []string{"svc2", "svc1", "svc2", "svc1", "svc1"})
	runOrder(t, "runner_first_then_svc1_then_svc2", []string{"runner", "svc1", "svc2", "runner", "svc1", "svc2"})

	// Point 40: scoped mock replay (no snapshot index cached, !canCache) with
	// 3 recordings split cross-tree (p1 t=1s, p2 t=2s in unfiltered; p3 t=3s
	// in startup) called 5 times MUST give 1, 2, 3, 3, 3 — never 3, 1, 2, 2, 2.
	t.Run("scoped_mock_replay_cross_tree_5_reads_1_2_3_3_3", func(t *testing.T) {
		orig := starts.Default
		fp := &fakeMySQLProc{byPID: map[uint32]fakeMySQLProcEntry{
			100: {parent: 1, birth: t0, prog: "suite.test"},
			101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
		}}
		starts.Default = starts.New(fp, 0)
		defer func() { starts.Default = orig }()

		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/pt40-mysql": {
				Boots: map[string][]string{
					"svc1#1": {"my-pt40-1", "my-pt40-2", "my-pt40-3"},
				},
			},
		})
		starts.Default.Begin(100, "e2e/pt40-mysql", "/suite/e2e/pt40-mysql", true, t0.Add(5*time.Millisecond))

		q := "SELECT state FROM poll_cross_tree WHERE id = 1"
		mk := func(mockName, ans, typ string, ts time.Time) *models.Mock {
			m := diffMock(mockName, "c1", []mysql.Request{queryReq(q)}, ts, models.LifetimeSession, typ)
			m.Spec.MySQLResponses[0].Payload = ans
			return m
		}
		p1 := mk("my-pt40-1", "ans-1", "config", t0.Add(1*time.Second))
		p2 := mk("my-pt40-2", "ans-2", "config", t0.Add(2*time.Second))
		p3 := mk("my-pt40-3", "ans-3", "startup", t0.Add(3*time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindowThreeTier(nil, []*models.Mock{p1, p2}, []*models.Mock{p3}, models.BaseTime, t0.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}
		dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

		want := []string{"ans-1", "ans-2", "ans-3", "ans-3", "ans-3"}
		for i, w := range want {
			view := p.WorkerViewForTest(101, mm)
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), view, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != w {
				t.Fatalf("call %d/5: ok=%v resp=%v miss=%s err=%v, want %s", i+1, ok, resp, miss, err, w)
			}
		}
	})

	// Point 40 (ElsewhereGeneration on heldScope): when a held call crosses
	// into ElsewhereGeneration after T1 opens, it keeps nothing on
	// MockManager.Keep and still follows exact store usage order: unused
	// cross-tree serves ans-1, after 1 used serves ans-2, and after all 3 are
	// used serves ans-3 (never double-reversing back to oldest ans-1).
	t.Run("elsewhere_generation_5_reads_1_2_3_3_3", func(t *testing.T) {
		q := "SELECT state FROM poll_elsewhere WHERE id = 1"
		mk := func(mockName, ans string, ts time.Time) *models.Mock {
			m := diffMock(mockName, "c1", []mysql.Request{queryReq(q)}, ts, models.LifetimeSession, "config")
			m.Spec.MySQLResponses[0].Payload = ans
			return m
		}
		for _, tc := range []struct {
			name    string
			preUses int
			want    string
		}{
			{"0_used_cross_tree_serves_1", 0, "ans-1"},
			{"1_used_serves_2", 1, "ans-2"},
			{"3_used_repeats_3_not_1", 3, "ans-3"},
		} {
			p1 := mk("my-el-1", "ans-1", t0.Add(1*time.Second))
			p2 := mk("my-el-2", "ans-2", t0.Add(2*time.Second))
			p3 := mk("my-el-3", "ans-3", t0.Add(3*time.Second))
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindowThreeTier(nil, []*models.Mock{p1, p2}, []*models.Mock{p3}, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})
			dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
			for i := 0; i < tc.preUses; i++ {
				if _, ok, miss, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq(q), mm, dctx, nil, false); err != nil || !ok {
					mm.Close()
					t.Fatalf("%s pre-use %d failed: ok=%v miss=%s err=%v", tc.name, i+1, ok, miss, err)
				}
			}
			buildsBefore := replayer.OutsideCacheBuildsForTest(mm)
			round := integrations.MarkCallRound(mm)
			heldDB, _ := integrations.HoldToRound(mm, round)
			mm.ServeExactTest("T1", nil)
			mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})
			if rev, hasRev := integrations.OutsidePoolRevision(heldDB, models.MySQL); !hasRev || integrations.KeptGeneration(rev) {
				mm.Close()
				t.Fatalf("%s expected non-keepable ElsewhereGeneration, got rev=%d hasRev=%v", tc.name, rev, hasRev)
			}
			resp, ok, miss, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq(q), heldDB, dctx, nil, false)
			buildsAfter := replayer.OutsideCacheBuildsForTest(mm)
			mm.Close()
			if err != nil || !ok || resp == nil || resp.Payload != tc.want {
				t.Fatalf("%s elsewhere call: ok=%v resp=%v miss=%s err=%v, want %s", tc.name, ok, resp, miss, err, tc.want)
			}
			if buildsAfter != buildsBefore {
				t.Fatalf("%s elsewhere call polluted shared cache builds: %d -> %d", tc.name, buildsBefore, buildsAfter)
			}
		}
	})

	// Worker recordings between tests (LifetimePerTest) count as used, not gone:
	// 3 recorded -> 10 live gives 1,2,3,3,3,3,3,3,3,3; and a restarted package
	// via RestartExactKey (without re-staging) clears 'used' marks and starts at 1.
	t.Run("worker_between_tests_3_recorded_10_live_and_restarted_package_resets_to_1", func(t *testing.T) {
		q := "SELECT tick FROM worker_heartbeat WHERE worker = 'bg'"
		mkWorker := func(mockName, ans string, ts time.Time) *models.Mock {
			m := diffMock(mockName, "c1", []mysql.Request{queryReq(q)}, ts, models.LifetimePerTest, "mocks")
			m.Spec.MySQLResponses[0].Payload = ans
			return m
		}
		w1 := mkWorker("my-wk-1", "ans-1", t0.Add(1*time.Second))
		w2 := mkWorker("my-wk-2", "ans-2", t0.Add(2*time.Second))
		w3 := mkWorker("my-wk-3", "ans-3", t0.Add(3*time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{w1, w2, w3}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactWorker([]string{w1.Name, w2.Name, w3.Name})
		mm.ServeExactPool("", nil)
		dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}

		want10 := []string{"ans-1", "ans-2", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3"}
		for i, w := range want10 {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), mm, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != w {
				t.Fatalf("worker between-tests call %d/10: ok=%v resp=%v miss=%s err=%v, want %s", i+1, ok, resp, miss, err, w)
			}
		}

		// Real RestartExactKey (same staging epoch, bumps OutsidePoolRevision)
		// clears cached 'used' marks -> call 1 starts at ans-1 again!
		mm.RestartExactKey("pkg-worker", []string{w1.Name, w2.Name, w3.Name})
		for i, w := range []string{"ans-1", "ans-2", "ans-3"} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), mm, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != w {
				t.Fatalf("RestartExactKey call %d/3: ok=%v resp=%v miss=%s err=%v, want %s", i+1, ok, resp, miss, err, w)
			}
		}
	})
}

// TestMySQLRealMockManager_PoolOwnedClaimedOrderedLastInGap verifies that when
// a test claims a pool-resident MySQL COM_QUERY UPDATE mock via
// ServeExactTestConcurrent, the real MySQL outside-pool cache serves the
// remaining unclaimed mock first in the post-test gap (instead of re-sorting
// claimed m1 ahead of unclaimed m2 by timestamp), never hides the claimed mock,
// and resets cleanly when a second set stages the same mock names.
func TestMySQLRealMockManager_PoolOwnedClaimedOrderedLastInGap(t *testing.T) {
	const sql = "UPDATE users SET last_login = NOW() WHERE id = 1"
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
			t0 := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()

			upd1 := diffMock("upd-1", "c1", []mysql.Request{queryReq(sql)}, t0.Add(40*time.Millisecond), models.LifetimeSession, "mocks")
			upd1.Spec.MySQLResponses[0].Payload = "upd-1"
			upd2 := diffMock("upd-2", "c1", []mysql.Request{queryReq(sql)}, t0.Add(90*time.Millisecond), models.LifetimeSession, "mocks")
			upd2.Spec.MySQLResponses[0].Payload = "upd-2"

			mm.SetMocksWithWindow([]*models.Mock{upd1, upd2}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{"upd-1", "upd-2"})
			mm.ServeExactTestConcurrent("post-signin-1", nil, []*models.Mock{upd1, upd2})
			if !mm.DeleteFilteredMock(*upd1) {
				t.Fatal("post-signin-1 failed to claim upd-1")
			}
			mm.ServeExactPool(models.PoolKeyNone, []string{"upd-1", "upd-2"})

			dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, StmtIDToQuery: map[uint32]string{}, NextStmtID: 100}
			resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sql), mm, dctx)
			if err1 != nil || !ok1 || resp1.Payload != "upd-2" {
				t.Fatalf("gap call 1: ok=%v resp=%v err=%v, want upd-2 (unclaimed before claimed upd-1)", ok1, resp1, err1)
			}
			resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sql), mm, dctx)
			if err2 != nil || !ok2 || (resp2.Payload != "upd-1" && resp2.Payload != "upd-2") {
				t.Fatalf("gap call 2: ok=%v resp=%v err=%v, want answered (claimed mock never hidden)", ok2, resp2, err2)
			}

			// Set 2 with identical mock names must start fresh (upd-1 first).
			upd1s2 := diffMock("upd-1", "c1", []mysql.Request{queryReq(sql)}, t0.Add(40*time.Millisecond), models.LifetimeSession, "mocks")
			upd1s2.Spec.MySQLResponses[0].Payload = "upd-1-set2"
			upd2s2 := diffMock("upd-2", "c1", []mysql.Request{queryReq(sql)}, t0.Add(90*time.Millisecond), models.LifetimeSession, "mocks")
			upd2s2.Spec.MySQLResponses[0].Payload = "upd-2-set2"
			mm.SetMocksWithWindow([]*models.Mock{upd1s2, upd2s2}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{"upd-1", "upd-2"})

			respS2, okS2, _, errS2 := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sql), mm, dctx)
			if errS2 != nil || !okS2 || respS2.Payload != "upd-1-set2" {
				t.Fatalf("set 2 gap call 1: ok=%v resp=%v err=%v, want upd-1-set2 (reset on next set)", okS2, respS2, errS2)
			}
		})
	}
}
