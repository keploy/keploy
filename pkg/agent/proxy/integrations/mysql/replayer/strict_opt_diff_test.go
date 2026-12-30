package replayer_test

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// TestStrictOpt_Differential1000Sequences_ExecuteParamAndFullScan runs 1,000
// randomized call sequences side-by-side through real proxy.MockManager
// (TreeDb with executeParamIndex/queryIndex/executeIndex vs fullScan=true)
// covering:
//   - cross-type numerics (int32/int64/uint64/float32/float64) & float32 collisions
//   - double-rounding 64-bit integer values routing to keyExecuteParamSkip
//   - Pass 1 -> Pass 2 step-down (Unsigned/Type mismatch in the same param bucket)
//   - mixed LifetimePerTest and LifetimeSession pools
//   - ReqBodyNoise/Noise/Clocks/Variables mocks
//   - legacy recorded (NewParamsBindFlag=0, FieldTypeString) mocks
//   - named and unnamed trailing query attributes
//   - '?' inside single quotes ('why?'), '---\v?\n', '--\x7f?\n', and '\' escapes
//   - >4 KiB COM_QUERY statements exercising queryIndexKey bucketing
//   - unmatched calls ("not found")
//
// Asserts that keyed matching and full-scan matching return the exact same
// answer (served mock or miss) on every call across all 1,000 sequences.
func TestStrictOpt_Differential1000Sequences_ExecuteParamAndFullScan(t *testing.T) {
	const (
		qNumeric    = "SELECT v FROM num_tbl WHERE id = ?"
		qDblRound   = "SELECT v FROM dbl_tbl WHERE id = ?"
		qQuoted     = "SELECT v FROM faq WHERE title = 'why?' AND id = ?"
		qTripleDash = "SELECT v FROM faq WHERE a = 1---\v?\n + 2 AND id = ?"
		qDelComment = "SELECT v FROM faq --\x7f?\n WHERE id = ?"
		qLegacy     = "SELECT v FROM legacy_tbl WHERE id = ?"
		qNoisy      = "SELECT v FROM noisy_tbl WHERE id = ?"
		qNamed      = "SELECT v FROM attr_tbl WHERE id = ?"
		qPerTest    = "SELECT v FROM pt_tbl WHERE id = ?"
		qOverflow   = "SELECT v FROM big_tbl WHERE payload = '"
		// int64 value whose direct float32 conversion differs from float32(float64(v)).
		dblRoundVal = int64(576460855382638591)
	)
	bigPad := strings.Repeat("abcdefghij", 450) // >4096 B

	mkExec := func(stmtID uint32, sqlText string, newParamsFlag uint8, params []mysql.Parameter) mysql.Request {
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       stmtID,
				IterationCount:    1,
				NewParamsBindFlag: newParamsFlag,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		}}
		if sqlText != "" {
			req.SetStoredQuery(sqlText)
		}
		return req
	}

	buildPool := func() []*models.Mock {
		var pool []*models.Mock
		ts := diffBase
		nextTS := func() time.Time {
			ts = ts.Add(time.Millisecond)
			return ts
		}
		// 1. Numeric cohort: int64(42), unsigned uint32(7) vs signed int32(7)
		//    (same param bucket -> Pass 1 -> Pass 2 step-down).
		pool = append(pool,
			diffMock("num-i64-42", "c1", []mysql.Request{mkExec(11, qNumeric, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}})}, nextTS(), models.LifetimeSession, "config"),
			diffMock("num-u32-7", "c1", []mysql.Request{mkExec(11, qNumeric, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Unsigned: true, Value: uint32(7)}})}, nextTS(), models.LifetimeSession, "config"),
			diffMock("num-i32-7", "c1", []mysql.Request{mkExec(11, qNumeric, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(7)}})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 2. Genuine double-rounding int64 on its own statement -> keyExecuteParamSkip.
		pool = append(pool,
			diffMock("dbl-round-i64", "c1", []mysql.Request{mkExec(17, qDblRound, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: dblRoundVal}})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 3. Quoted '?' with unnamed trailing attribute BEFORE plain mock.
		pool = append(pool,
			diffMock("quoted-attr-first", "c1", []mysql.Request{mkExec(12, qQuoted, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
				{Type: uint16(mysql.FieldTypeString), Value: "extra-attr"},
			})}, nextTS(), models.LifetimeSession, "config"),
			diffMock("quoted-plain-second", "c1", []mysql.Request{mkExec(12, qQuoted, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
			})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 4. '---\v?\n' comment with unnamed trailing attribute BEFORE plain mock.
		pool = append(pool,
			diffMock("tridash-attr-first", "c1", []mysql.Request{mkExec(13, qTripleDash, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
				{Type: uint16(mysql.FieldTypeString), Value: "extra-attr"},
			})}, nextTS(), models.LifetimeSession, "config"),
			diffMock("tridash-plain-second", "c1", []mysql.Request{mkExec(13, qTripleDash, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
			})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 5. '--\x7f?\n' (DEL control byte) comment with unnamed trailing attribute BEFORE plain mock.
		pool = append(pool,
			diffMock("del-attr-first", "c1", []mysql.Request{mkExec(18, qDelComment, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
				{Type: uint16(mysql.FieldTypeString), Value: "extra-attr"},
			})}, nextTS(), models.LifetimeSession, "config"),
			diffMock("del-plain-second", "c1", []mysql.Request{mkExec(18, qDelComment, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(42)},
			})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 6. Legacy recorded (NewParamsBindFlag=0, FieldTypeString) mock.
		pool = append(pool,
			diffMock("legacy-42", "c1", []mysql.Request{mkExec(14, qLegacy, 0, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "42"},
			})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 7. Noisy mock (ReqBodyNoise on param 0 -> keyExecuteParamSkip).
		noisy := diffMock("noisy-any", "c1", []mysql.Request{mkExec(15, qNoisy, 1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "old-val"},
		})}, nextTS(), models.LifetimeSession, "config")
		noisy.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0": {}}
		pool = append(pool, noisy)
		// 8. Named trailing query attribute mock.
		pool = append(pool,
			diffMock("named-attr", "c1", []mysql.Request{mkExec(16, qNamed, 1, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLong), Value: int32(9)},
				{Type: uint16(mysql.FieldTypeString), Name: "trace_id", Value: "t-1"},
			})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 9. Mixed LifetimePerTest + LifetimeSession mocks for Pass 1 perTestTier
		//    followed by session executeParamIndex fallback.
		pool = append(pool,
			diffMock("pt-row-1", "c1", []mysql.Request{mkExec(19, qPerTest, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(1)}})}, nextTS(), models.LifetimePerTest, "mocks"),
			diffMock("pt-sess-1", "c1", []mysql.Request{mkExec(19, qPerTest, 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(1)}})}, nextTS(), models.LifetimeSession, "config"),
		)
		// 10. >4 KiB COM_QUERY mocks (same head/mid/tail except at offset 200 -> queryIndexKey collision).
		qBig1 := qOverflow + bigPad[:200] + "AAA" + bigPad[203:] + "'"
		qBig2 := qOverflow + bigPad[:200] + "BBB" + bigPad[203:] + "'"
		pool = append(pool,
			diffMock("big-q-1", "c1", []mysql.Request{queryReq(qBig1)}, nextTS(), models.LifetimeSession, "config"),
			diffMock("big-q-2", "c1", []mysql.Request{queryReq(qBig2)}, nextTS(), models.LifetimeSession, "config"),
		)
		return pool
	}

	pool := buildPool()
	eng := replayer.StrictEngineForTest()
	rng := rand.New(rand.NewSource(20261224))

	qBig1 := qOverflow + bigPad[:200] + "AAA" + bigPad[203:] + "'"
	qBig2 := qOverflow + bigPad[:200] + "BBB" + bigPad[203:] + "'"
	qBigMiss := qOverflow + bigPad[:200] + "ZZZ" + bigPad[203:] + "'"

	reqCatalog := []mysql.Request{
		mkExec(11, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(42)}}),
		mkExec(11, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeFloat), Value: float32(42)}}),
		mkExec(11, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(7)}}),
		mkExec(11, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Unsigned: true, Value: uint32(7)}}),
		mkExec(11, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(99999)}}), // miss
		mkExec(17, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: dblRoundVal}}),
		mkExec(17, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeFloat), Value: float32(dblRoundVal)}}),
		mkExec(12, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}),
		mkExec(12, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}, {Type: uint16(mysql.FieldTypeString), Value: "extra-attr"}}),
		mkExec(13, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(42)}}),
		mkExec(13, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(42)}, {Type: uint16(mysql.FieldTypeString), Value: "extra-attr"}}),
		mkExec(18, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(42)}}),
		mkExec(18, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(42)}, {Type: uint16(mysql.FieldTypeString), Value: "extra-attr"}}),
		mkExec(14, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "42"}}),
		mkExec(14, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "missing"}}), // miss
		mkExec(15, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "fresh-live-val"}}),
		mkExec(16, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(9)}, {Type: uint16(mysql.FieldTypeString), Name: "trace_id", Value: "t-1"}}),
		mkExec(19, "", 1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong), Value: int32(1)}}),
		queryReq(qBig1),
		queryReq(qBig2),
		queryReq(qBigMiss), // miss
	}

	wireStmtMap := func(s *diffSide) {
		s.dctx.StmtIDToQuery[11] = qNumeric
		s.dctx.StmtIDToQuery[12] = qQuoted
		s.dctx.StmtIDToQuery[13] = qTripleDash
		s.dctx.StmtIDToQuery[14] = qLegacy
		s.dctx.StmtIDToQuery[15] = qNoisy
		s.dctx.StmtIDToQuery[16] = qNamed
		s.dctx.StmtIDToQuery[17] = qDblRound
		s.dctx.StmtIDToQuery[18] = qDelComment
		s.dctx.StmtIDToQuery[19] = qPerTest
		for _, id := range []uint32{11, 12, 13, 14, 15, 16, 17, 18, 19} {
			s.dctx.PreparedStatements[id] = &mysql.StmtPrepareOkPacket{StatementID: id, NumParams: 1}
		}
	}

	ref, fast := newDiffSide(t, pool), newDiffSide(t, pool)
	defer ref.mm.Close()
	defer fast.mm.Close()
	wireStmtMap(ref)
	wireStmtMap(fast)
	ref.stage(diffBase, diffBase.Add(time.Minute))
	fast.stage(diffBase, diffBase.Add(time.Minute))

	// 1,000 random sequences (each 4 calls = 4,000 matched commands total).
	for seq := 0; seq < 1000; seq++ {
		if seq == 500 {
			// Also test no-window staging across the second half.
			ref.stageNoWindow()
			fast.stageNoWindow()
		}
		for step := 0; step < 4; step++ {
			req := reqCatalog[rng.Intn(len(reqCatalog))]
			want := ref.match(context.Background(), req, eng, true)
			got := fast.match(context.Background(), req, eng, false)
			if want != got {
				t.Fatalf("seq %d step %d: keyed=%q != fullScan=%q", seq, step, got, want)
			}
		}
	}
}

// TestStrictOpt_LostStatementsParity exercises the O(N log N) prefix-minimum
// lostStatements path under an active test window with unnamed LifetimePerTest
// COM_STMT_EXECUTE mocks, multi-connection PREPARE timestamps (including zero
// timestamps), and an out-of-window fallback mock so lostStatements actually
// executes and produces a structured miss naming only the genuinely lost mocks.
func TestStrictOpt_LostStatementsParity(t *testing.T) {
	t0 := diffBase
	winStart, winEnd := t0, t0.Add(10*time.Second)

	prep1 := diffPrepareMock("prep-c1-id1", "c1", "SELECT a FROM t WHERE id = ?", 1, t0.Add(2*time.Second))
	prep2 := diffPrepareMock("prep-c1-id2", "c1", "SELECT b FROM t WHERE id = ?", 2, t0.Add(5*time.Second))
	prepZero := diffPrepareMock("prep-c2-zero", "c2", "SELECT c FROM t WHERE id = ?", 1, time.Time{})
	// Unnamed per-test COM_STMT_EXECUTE mocks inside the active window (no MetaQuery).
	//   - exec-c1-before (stmtID=3, t0+1s) precedes prep1 (t0+2s) -> NOT lost
	//   - exec-c1-after  (stmtID=3, t0+3s) follows prep1 (id=1 < 3, t0+2s) -> LOST
	//   - exec-c2-after  (stmtID=2, t0+1s) follows prepZero (id=1 < 2, zero time) -> LOST
	execC1Before := diffMock("exec-c1-before", "c1", []mysql.Request{executeReq(3, "v1")}, t0.Add(1*time.Second), models.LifetimePerTest, "mocks")
	execC1After := diffMock("exec-c1-after", "c1", []mysql.Request{executeReq(3, "v2")}, t0.Add(3*time.Second), models.LifetimePerTest, "mocks")
	execC2After := diffMock("exec-c2-after", "c2", []mysql.Request{executeReq(2, "v3")}, t0.Add(1*time.Second), models.LifetimePerTest, "mocks")
	// Out-of-window fallback mock with same query shape so matchedMock != nil and
	// !mockInCurrentWindow(matchedMock), triggering unknownStatementsMiss(lost, ...).
	outFallback := diffMock("exec-out-fallback", "c3", []mysql.Request{executeReq(7, "other")}, t0.Add(20*time.Second), models.LifetimePerTest, "mocks")

	pool := []*models.Mock{prep1, prep2, prepZero, execC1Before, execC1After, execC2After, outFallback}
	ref, fast := newDiffSide(t, pool), newDiffSide(t, pool)
	defer ref.mm.Close()
	defer fast.mm.Close()
	ref.dctx.StmtIDToQuery[7] = "SELECT d FROM t WHERE id = ?"
	fast.dctx.StmtIDToQuery[7] = "SELECT d FROM t WHERE id = ?"
	ref.stage(winStart, winEnd)
	fast.stage(winStart, winEnd)
	eng := replayer.StrictEngineForTest()

	req := executeReq(7, "live-miss")
	want := ref.match(context.Background(), req, eng, true)
	got := fast.match(context.Background(), req, eng, false)
	if want != got {
		t.Fatalf("lostStatements parity mismatch:\n fullScan: %s\n keyed:    %s", want, got)
	}
	// Verify lostStatements actually ran and the why: clause identifies
	// exactly the two lost mocks (and not exec-c1-before).
	whyIdx := strings.Index(got, "why:")
	if whyIdx < 0 {
		t.Fatalf("expected why: clause from lostStatements in miss output, got:\n%s", got)
	}
	whyClause := got[whyIdx:]
	if nextIdx := strings.Index(whyClause, " nextSteps:"); nextIdx >= 0 {
		whyClause = whyClause[:nextIdx]
	}
	if !strings.Contains(whyClause, "exec-c1-after") || !strings.Contains(whyClause, "exec-c2-after") {
		t.Fatalf("expected lostStatements why: to name exec-c1-after and exec-c2-after, got:\n%s", whyClause)
	}
	if strings.Contains(whyClause, "exec-c1-before") {
		t.Fatalf("exec-c1-before preceded all prepares on c1 and must not be reported lost in why:, got:\n%s", whyClause)
	}
}
