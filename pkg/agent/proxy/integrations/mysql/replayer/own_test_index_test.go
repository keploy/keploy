package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMySQLOwnTestIndex_Point25AndAuthRegressions(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}

	t.Run("r1r21_masked_query_and_exec_login_order", func(t *testing.T) {
		noise := []string{"^\\[REDACTED\\]$"}
		mqApp := mkTestMySQLQueryMock(t, "m-q-app", "SELECT id FROM sessions WHERE tok = '[REDACTED]'", "mq-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, noise)
		mqRoot := mkTestMySQLQueryMock(t, "m-q-root", "SELECT id FROM sessions WHERE tok = '[REDACTED]'", "mq-root", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "root"}, noise)
		mSeedQ := mkTestMySQLQueryMock(t, "m-q-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmQ := makeExactTestMySQLManager(t, "r1r21-mq", []*models.Mock{mSeedQ, mqApp, mqRoot}, nil, []*models.Mock{mSeedQ, mqApp, mqRoot}, winStart, winEnd, base.Add(time.Minute))
		// Seed a second live login so multi-login ranking is active.
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmQ, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		rootCtx := &wire.DecodeContext{Database: "shop", Username: "root"}
		rq, okq, _, errq := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT id FROM sessions WHERE tok = 'live-tok-1'"), mmQ, rootCtx)
		if errq != nil || !okq || okInfo(rq) != "mq-root" {
			t.Fatalf("masked QUERY [app_user,root] live root = (%q, %v, %v), want mq-root", okInfo(rq), okq, errq)
		}

		prepSQL := "SELECT id FROM sessions WHERE tok = ?"
		meApp := mkTestMySQLExecMock(t, "m-e-app", prepSQL, []mysql.Parameter{{Type: 0xfe, Value: "[REDACTED]"}}, "me-app", base.Add(1*time.Second), noise)
		meApp.Spec.Metadata["database"] = "shop"
		meApp.Spec.Metadata["user"] = "app_user"
		meRoot := mkTestMySQLExecMock(t, "m-e-root", prepSQL, []mysql.Parameter{{Type: 0xfe, Value: "[REDACTED]"}}, "me-root", base.Add(2*time.Second), noise)
		meRoot.Spec.Metadata["database"] = "shop"
		meRoot.Spec.Metadata["user"] = "root"
		mSeedE := mkTestMySQLQueryMock(t, "m-e-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmE := makeExactTestMySQLManager(t, "r1r21-me", []*models.Mock{mSeedE, meApp, meRoot}, nil, []*models.Mock{mSeedE, meApp, meRoot}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmE, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		execCtx := &wire.DecodeContext{
			Database:           "shop",
			Username:           "root",
			StmtIDToQuery:      map[uint32]string{1: prepSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		re, oke, _, erre := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: 0xfe, Value: "live-tok-1"}}), mmE, execCtx)
		if erre != nil || !oke || okInfo(re) != "me-root" {
			t.Fatalf("masked EXECUTE [app_user,root] live root = (%q, %v, %v), want me-root", okInfo(re), oke, erre)
		}
	})

	t.Run("r1r21_min_auth_rank_preserves_schema_and_user_order_when_min_gt_0", func(t *testing.T) {
		q := "SELECT v FROM settings WHERE k = 'theme'"
		// CI different login + multi-DB: [db_a/app_user (rank 3), db_b/app_user (rank 2)], live db_b/root -> db_b wins.
		mDBA := mkTestMySQLQueryMock(t, "mr-dba", q, "ans-dba", base.Add(1*time.Second), map[string]string{"database": "db_a", "user": "app_user"}, nil)
		mDBB := mkTestMySQLQueryMock(t, "mr-dbb", q, "ans-dbb", base.Add(2*time.Second), map[string]string{"database": "db_b", "user": "app_user"}, nil)
		mm1 := makeExactTestMySQLManager(t, "r1r21-minrank-db", []*models.Mock{mDBA, mDBB}, nil, []*models.Mock{mDBA, mDBB}, winStart, winEnd, base.Add(time.Minute))
		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm1, &wire.DecodeContext{Database: "db_b", Username: "root"})
		if err1 != nil || !ok1 || okInfo(r1) != "ans-dbb" {
			t.Fatalf("CI diff-login multi-DB = (%q, %v, %v), want ans-dbb", okInfo(r1), ok1, err1)
		}

		// CI different DB + multi-user (with 2 live logins seen): [shop/alice, shop/bob], live shop_ci/bob -> bob wins.
		mAlice := mkTestMySQLQueryMock(t, "mr-alice", q, "ans-alice", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		mBob := mkTestMySQLQueryMock(t, "mr-bob", q, "ans-bob", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mSeedU := mkTestMySQLQueryMock(t, "mr-seed-u", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "alice"}, nil)
		mm2 := makeExactTestMySQLManager(t, "r1r21-minrank-user", []*models.Mock{mSeedU, mAlice, mBob}, nil, []*models.Mock{mSeedU, mAlice, mBob}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm2, &wire.DecodeContext{Database: "shop_ci", Username: "alice"})
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(q), mm2, &wire.DecodeContext{Database: "shop_ci", Username: "bob"})
		if err2 != nil || !ok2 || okInfo(r2) != "ans-bob" {
			t.Fatalf("CI diff-DB multi-user = (%q, %v, %v), want ans-bob", okInfo(r2), ok2, err2)
		}
	})

	t.Run("r1r21_unknown_then_knownB_then_knownA_pairing_prefers_own_user", func(t *testing.T) {
		u := "11111111-1111-4111-8111-111111111111"
		v := "99999999-9999-4999-8999-999999999999"
		tUnk := mkTestMySQLQueryMock(t, "p-u-1", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", u), "unk-1", base.Add(1*time.Second), map[string]string{"database": "shop"}, nil)
		tBob := mkTestMySQLQueryMock(t, "p-u-2", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", u), "bob-2", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		tAlice := mkTestMySQLQueryMock(t, "p-u-3", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", u), "alice-3", base.Add(3*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		tSeed := mkTestMySQLQueryMock(t, "p-u-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "bob"}, nil)
		mm := makeExactTestMySQLManager(t, "r1r21-uka", []*models.Mock{tSeed, tUnk, tBob, tAlice}, nil, []*models.Mock{tSeed, tUnk, tBob, tAlice}, winStart, winEnd, base.Add(time.Minute))
		live := liveQueryReq(fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", v))
		aliceCtx := &wire.DecodeContext{Database: "shop", Username: "alice"}
		bobCtx := &wire.DecodeContext{Database: "shop", Username: "bob"}
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mm, bobCtx)
		r1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, aliceCtx)
		r2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, aliceCtx)
		r3, ok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, bobCtx)
		// Point 31: two known logins (bob, alice) exist alongside Unknown, so
		// same known (alice-3) comes first, then Unknown (unk-1), then bob-2.
		if !ok1 || okInfo(r1) != "alice-3" || !ok2 || okInfo(r2) != "unk-1" || !ok3 || okInfo(r3) != "bob-2" {
			t.Fatalf("unknown->bob->alice = (%q/%v, %q/%v, %q/%v), want (alice-3, unk-1, bob-2)",
				okInfo(r1), ok1, okInfo(r2), ok2, okInfo(r3), ok3)
		}
	})

	t.Run("own_index_door_a_exact_beats_drifted_and_door_c_startup_beats_door_d", func(t *testing.T) {
		const n = 60
		own := make([]*models.Mock, 0, n+1)
		for i := 0; i < n; i++ {
			q := fmt.Sprintf("INSERT INTO jobs (id, kind) VALUES ('550e8400-e29b-41d4-a716-%012d', 'sync')", i+1)
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("idx-d-%d", i), q, fmt.Sprintf("drifted-%d", i), base.Add(time.Duration(i)*time.Millisecond), map[string]string{"database": "shop"}, nil))
		}
		exactUUID := "6ba7b810-9dad-41d1-80b4-000000000777"
		exactQ := fmt.Sprintf("INSERT INTO jobs (id, kind) VALUES ('%s', 'sync')", exactUUID)
		own = append(own, mkTestMySQLQueryMock(t, "idx-exact-last", exactQ, "exact-last", base.Add(time.Duration(n+1)*time.Millisecond), map[string]string{"database": "shop"}, nil))
		startupQ := "INSERT INTO jobs (id, kind) VALUES ('77777777-7777-4777-8777-777777777777', 'sync')"
		startupMock := mkTestMySQLStartupQueryMock(t, "idx-startup-exact", startupQ, "startup-exact", base.Add(-time.Minute))
		mm := makeExactTestMySQLManager(t, "idx-doors", own, []*models.Mock{startupMock}, own, winStart, winEnd, base.Add(time.Minute))
		dctx := &wire.DecodeContext{Database: "shop"}

		// Door (a): exact match at index #60 beats drifted #0..59.
		re1, oke1, _, erre1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(exactQ), mm, dctx)
		if erre1 != nil || !oke1 || okInfo(re1) != "exact-last" {
			t.Fatalf("Door (a) exact-last = (%q, %v, %v), want exact-last", okInfo(re1), oke1, erre1)
		}
		// Door (c): equal startup copy beats own drifted look-alikes.
		rs1, oks1, _, errs1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(startupQ), mm, dctx)
		if errs1 != nil || !oks1 || okInfo(rs1) != "startup-exact" {
			t.Fatalf("Door (c) startup-exact = (%q, %v, %v), want startup-exact", okInfo(rs1), oks1, errs1)
		}
		// Door (d): brand-new UUID takes cursor #0 in recorded order.
		rd1, okd1, _, errd1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("INSERT INTO jobs (id, kind) VALUES ('88888888-8888-4888-8888-888888888888', 'sync')"), mm, dctx)
		if errd1 != nil || !okd1 || okInfo(rd1) != "drifted-0" {
			t.Fatalf("Door (d) drifted-0 = (%q, %v, %v), want drifted-0", okInfo(rd1), okd1, errd1)
		}
	})

	t.Run("own_index_batches_no_noise_one_rule_secret_masking_and_concurrent_race", func(t *testing.T) {
		const n = 80
		dctx := &wire.DecodeContext{Database: "shop"}
		prepSQL := "INSERT INTO outbox_jobs (id, secret_tok, kind) VALUES (?, ?, ?)"
		execCtx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: prepSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
		}

		// Mode A: One statement noise rule (ReqBodyNoise) on COM_QUERY and COM_STMT_EXECUTE.
		qNoiseMocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("nr-q-%d", i), fmt.Sprintf("INSERT INTO outbox_jobs (id, secret_tok, kind) VALUES ('550e8400-e29b-41d4-a716-%012d', 'tok-rec-%d', 'sync')", i+1, i), fmt.Sprintf("nr-q-ans-%d", i), base.Add(time.Duration(i)*time.Millisecond), map[string]string{"database": "shop"}, nil)
			m.Spec.ReqBodyNoise = map[string][]string{
				"body.query.literals.0": {".*"},
				"body.query.literals.1": {".*"},
			}
			qNoiseMocks[i] = m
		}
		mmQN := makeExactTestMySQLManager(t, "idx-q-noise", qNoiseMocks, nil, qNoiseMocks, winStart, winEnd, base.Add(time.Minute))
		for i := 0; i < n; i++ {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO outbox_jobs (id, secret_tok, kind) VALUES ('6ba7b810-9dad-41d1-80b4-%012d', 'tok-live-%d', 'sync')", i+1001, i)), mmQN, dctx)
			if err != nil || !ok || okInfo(r) != fmt.Sprintf("nr-q-ans-%d", i) {
				t.Fatalf("noise-rule QUERY %d = (%q, %v, miss=%s, err=%v)", i, okInfo(r), ok, miss, err)
			}
		}

		// Mode B: Secret masking ON (mock.Noise) on COM_STMT_EXECUTE + concurrent workers (-race).
		maskNoise := []string{"^\\[REDACTED\\]$"}
		eMaskMocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			eMaskMocks[i] = mkTestMySQLExecMock(t, fmt.Sprintf("mk-e-%d", i), prepSQL, []mysql.Parameter{
				{Type: 0xfe, Value: "[REDACTED]"},
				{Type: 0xfe, Value: "[REDACTED]"},
				{Type: 0xfe, Value: "sync"},
			}, fmt.Sprintf("mk-e-ans-%d", i), base.Add(time.Duration(i)*time.Millisecond), maskNoise)
			eMaskMocks[i].Spec.Metadata["database"] = "shop"
		}
		mmEM := makeExactTestMySQLManager(t, "idx-e-mask", eMaskMocks, nil, eMaskMocks, winStart, winEnd, base.Add(time.Minute))
		coreM, logsM := observer.New(zap.InfoLevel)
		loggerM := zap.New(coreM)
		var wg sync.WaitGroup
		errCh := make(chan error, n)
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				wCtx := &wire.DecodeContext{
					Database:           "shop",
					StmtIDToQuery:      map[uint32]string{1: prepSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
				}
				for j := worker; j < n; j += 4 {
					req := liveExecReq(1, []mysql.Parameter{
						{Type: 0xfe, Value: fmt.Sprintf("6ba7b810-9dad-41d1-80b4-%012d", j+1001)},
						{Type: 0xfe, Value: fmt.Sprintf("sec-live-%d", j)},
						{Type: 0xfe, Value: "sync"},
					})
					if _, ok, miss, err := replayer.MatchForTest(ctx, loggerM, req, mmEM, wCtx); err != nil || !ok {
						errCh <- fmt.Errorf("masked EXEC %d failed: ok=%v miss=%s err=%v", j, ok, miss, err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		_ = execCtx
		if logsM.Len() == 0 {
			t.Fatal("masked EXEC batch emitted 0 masked-serve notices, want 1")
		}
	})
}
