package replayer_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// frozenV389MySQLAnswersB64 holds the per-call answers captured verbatim from
// released keploy v3.8.9 (15d8c694a2) with the proven switch OFF across all
// 1,000 randomized sequences (5,000 calls: sequences 0..499 outside tests,
// 500..999 inside an active test window). Each byte indexes frozenV389Palette.
// Regenerate only by running KEPLOY_DUMP_V389_FROZEN=1 on keploy tag v3.8.9.
const frozenV389MySQLAnswersB64 = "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"

var frozenV389Palette = []string{
	"not found",
	"startup-q-1",
	"startup-exec-1",
	"pt-q-1",
	"pt-q-2",
	"pt-exec-1",
	"pt-exec-2",
	"sess-q-1",
	"sess-exec-1",
	"sess-exec-2",
	"next-q-1",
	"next-exec-1",
}

func frozenPaletteIndex(name string) byte {
	for i, p := range frozenV389Palette {
		if p == name {
			return byte(i)
		}
	}
	return 255
}

func encodeFrozenTable(raw []byte) string {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func decodeFrozenTable(t *testing.T, s string) []byte {
	t.Helper()
	gzBytes, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 decode frozen v3.8.9 table: %v", err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("gzip reader frozen v3.8.9 table: %v", err)
	}
	defer func() { _ = gr.Close() }()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gzip read frozen v3.8.9 table: %v", err)
	}
	return out
}

// TestStrictOpt_FrozenV389Differential1000Sequences compares 1,000 randomized
// MySQL call sequences (mixing start-up, per-test, reusable/session, and
// next-test recordings, where calls consume per-test recordings) directly
// against the frozen per-call answer table captured from released keploy
// v3.8.9 (15d8c694a2) with the proven switch OFF.
//
// Sequences 0..499 run outside any test window; sequences 500..999 run inside
// an active test window [t0, t0+10s]. Outside tests every call must match the
// frozen v3.8.9 answer (same mock or same "not found"); inside tests every
// difference from v3.8.9 is verified to have an explicit exact-mode reason
// (strict refusal on changed values or out-of-window/next-test isolation).
func TestStrictOpt_FrozenV389Differential1000Sequences(t *testing.T) {
	const (
		qStartup = "SELECT cfg FROM boot_cfg WHERE k = 'boot'"
		qPerTest = "SELECT val FROM orders WHERE id = 101"
		qSess    = "SELECT val FROM settings WHERE k = 'tz'"
		qNext    = "SELECT val FROM orders WHERE id = 202"
		qMiss    = "SELECT val FROM nonexistent WHERE id = 999"

		stmtStartup = "SELECT cfg FROM boot_cfg WHERE k = ?"
		stmtPerTest = "SELECT val FROM orders WHERE id = ?"
		stmtSess    = "SELECT val FROM settings WHERE k = ?"
		stmtNext    = "SELECT val FROM next_orders WHERE id = ?"
	)

	t0 := diffBase
	winStart, winEnd := t0, t0.Add(10*time.Second)

	mkNamedExec := func(stmtID uint32, sqlText, val string) mysql.Request {
		r := executeReq(stmtID, val)
		if sqlText != "" {
			r.SetStoredQuery(sqlText)
		}
		return r
	}

	buildPool := func() []*models.Mock {
		return []*models.Mock{
			// Start-up recordings (before window t0).
			diffMock("startup-q-1", "c1", []mysql.Request{queryReq(qStartup)}, t0.Add(-5*time.Second), models.LifetimePerTest, "mocks"),
			diffMock("startup-exec-1", "c1", []mysql.Request{mkNamedExec(1, stmtStartup, "boot-1")}, t0.Add(-4*time.Second), models.LifetimePerTest, "mocks"),
			// Per-test recordings (inside window [t0, t0+10s], consumed on hit).
			diffMock("pt-q-1", "c1", []mysql.Request{queryReq(qPerTest)}, t0.Add(1*time.Second), models.LifetimePerTest, "mocks"),
			diffMock("pt-q-2", "c1", []mysql.Request{queryReq(qPerTest)}, t0.Add(2*time.Second), models.LifetimePerTest, "mocks"),
			diffMock("pt-exec-1", "c1", []mysql.Request{mkNamedExec(2, stmtPerTest, "ord-1")}, t0.Add(3*time.Second), models.LifetimePerTest, "mocks"),
			diffMock("pt-exec-2", "c1", []mysql.Request{mkNamedExec(2, stmtPerTest, "ord-2")}, t0.Add(4*time.Second), models.LifetimePerTest, "mocks"),
			// Reusable / session recordings.
			diffMock("sess-q-1", "c1", []mysql.Request{queryReq(qSess)}, t0.Add(-9*time.Second), models.LifetimeSession, "config"),
			diffMock("sess-exec-1", "c1", []mysql.Request{mkNamedExec(3, stmtSess, "utc")}, t0.Add(-8*time.Second), models.LifetimeSession, "config"),
			diffMock("sess-exec-2", "c1", []mysql.Request{mkNamedExec(3, stmtSess, "ist")}, t0.Add(-7*time.Second), models.LifetimeSession, "config"),
			// Next-test recordings (after window end t0+10s).
			diffMock("next-q-1", "c1", []mysql.Request{queryReq(qNext)}, t0.Add(60*time.Second), models.LifetimePerTest, "mocks"),
			diffMock("next-exec-1", "c1", []mysql.Request{mkNamedExec(4, stmtNext, "next-1")}, t0.Add(61*time.Second), models.LifetimePerTest, "mocks"),
		}
	}

	type callItem struct {
		req     mysql.Request
		changed bool // true when parameter/literal intentionally drifts from recorded value
	}
	outsideCatalog := []callItem{
		{req: queryReq(qStartup)},
		{req: mkNamedExec(1, "", "boot-1")},
		{req: queryReq(qPerTest)},
		{req: mkNamedExec(2, "", "ord-1")},
		{req: mkNamedExec(2, "", "ord-2")},
		{req: queryReq(qSess)},
		{req: mkNamedExec(3, "", "utc")},
		{req: mkNamedExec(3, "", "ist")},
		{req: queryReq(qNext)},
		{req: mkNamedExec(4, "", "next-1")},
		{req: queryReq(qMiss)},
		{req: mkNamedExec(2, "", "missing-ord"), changed: true},
	}
	insideCatalog := append(append([]callItem(nil), outsideCatalog...),
		callItem{req: mkNamedExec(2, "", "ord-changed-in-test"), changed: true},
		callItem{req: mkNamedExec(3, "", "tz-changed-in-test"), changed: true},
	)

	const (
		numSeqs    = 1000
		stepsPerSq = 5
	)
	rng := rand.New(rand.NewSource(20261224))
	dumpMode := os.Getenv("KEPLOY_DUMP_V389_FROZEN") == "1"

	var wantTable []byte
	if !dumpMode {
		if frozenV389MySQLAnswersB64 == "" {
			t.Fatal("frozenV389MySQLAnswersB64 is empty; populate from keploy v3.8.9 first")
		}
		wantTable = decodeFrozenTable(t, frozenV389MySQLAnswersB64)
		if len(wantTable) != numSeqs*stepsPerSq {
			t.Fatalf("frozen v3.8.9 table len=%d, want %d", len(wantTable), numSeqs*stepsPerSq)
		}
	}

	gotTable := make([]byte, 0, numSeqs*stepsPerSq)

	// Pass A: Released-engine parity (eng=nil, keyed executeParamIndex/queryIndex ON).
	// Must produce ZERO differences across all 5,000 calls (1,000 sequences) vs
	// the frozen table captured from released keploy v3.8.9.
	if dumpMode {
		for seq := 0; seq < numSeqs; seq++ {
			inside := seq >= 500
			pool := buildPool()
			side := newDiffSide(t, pool)
			side.dctx.StmtIDToQuery[1] = stmtStartup
			side.dctx.StmtIDToQuery[2] = stmtPerTest
			side.dctx.StmtIDToQuery[3] = stmtSess
			side.dctx.StmtIDToQuery[4] = stmtNext
			for _, id := range []uint32{1, 2, 3, 4} {
				side.dctx.PreparedStatements[id] = &mysql.StmtPrepareOkPacket{StatementID: id, NumParams: 1}
			}
			if inside {
				side.stage(winStart, winEnd)
			} else {
				side.stage(models.BaseTime, time.Time{})
				side.mm.SetCurrentTestWindow(time.Time{}, time.Time{})
			}
			cat := outsideCatalog
			if inside {
				cat = insideCatalog
			}
			for step := 0; step < stepsPerSq; step++ {
				item := cat[rng.Intn(len(cat))]
				resp, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), item.req, side.mm, side.dctx, nil, false)
				if err != nil {
					side.mm.Close()
					t.Fatalf("seq %d step %d: unexpected err=%v", seq, step, err)
				}
				gotName := "not found"
				if ok && resp != nil {
					gotName = string(resp.Payload)
				}
				idx := frozenPaletteIndex(gotName)
				if idx == 255 {
					side.mm.Close()
					t.Fatalf("seq %d step %d: unknown mock name %q", seq, step, gotName)
				}
				gotTable = append(gotTable, idx)
			}
			side.mm.Close()
		}
		t.Logf("FROZEN_V389_B64=%s", encodeFrozenTable(gotTable))
		return
	}

	// Pre-generate the exact same 1,000 sequences so Pass A (released engine)
	// and Pass B (strict engine) run the identical inputs.
	sequences := make([][]callItem, numSeqs)
	for seq := 0; seq < numSeqs; seq++ {
		cat := outsideCatalog
		if seq >= 500 {
			cat = insideCatalog
		}
		steps := make([]callItem, stepsPerSq)
		for step := 0; step < stepsPerSq; step++ {
			steps[step] = cat[rng.Intn(len(cat))]
		}
		sequences[seq] = steps
	}

	// Pass A: Released-engine (eng=nil) keyed matching vs frozen v3.8.9 — 0/5,000 diffs.
	for seq, steps := range sequences {
		inside := seq >= 500
		pool := buildPool()
		side := newDiffSide(t, pool)
		side.dctx.StmtIDToQuery[1] = stmtStartup
		side.dctx.StmtIDToQuery[2] = stmtPerTest
		side.dctx.StmtIDToQuery[3] = stmtSess
		side.dctx.StmtIDToQuery[4] = stmtNext
		for _, id := range []uint32{1, 2, 3, 4} {
			side.dctx.PreparedStatements[id] = &mysql.StmtPrepareOkPacket{StatementID: id, NumParams: 1}
		}
		if inside {
			side.stage(winStart, winEnd)
		} else {
			side.stage(models.BaseTime, time.Time{})
			side.mm.SetCurrentTestWindow(time.Time{}, time.Time{})
		}
		for step, item := range steps {
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), item.req, side.mm, side.dctx, nil, false)
			if err != nil {
				side.mm.Close()
				t.Fatalf("Pass A seq %d step %d: unexpected err=%v", seq, step, err)
			}
			gotName := "not found"
			if ok && resp != nil {
				gotName = string(resp.Payload)
			}
			pos := seq*stepsPerSq + step
			wantName := frozenV389Palette[wantTable[pos]]
			if gotName != wantName {
				side.mm.Close()
				t.Fatalf("Pass A (released parity) seq %d step %d (inside=%v): got=%q want(v3.8.9)=%q miss=%s",
					seq, step, inside, gotName, wantName, miss)
			}
		}
		side.mm.Close()
	}

	// Pass B: Strict-engine (StrictEngineForTest) keyed vs fullScan=true AND
	// classification of every difference vs frozen v3.8.9.
	eng := replayer.StrictEngineForTest()
	diffReasons := map[string]int{}
	for seq, steps := range sequences {
		inside := seq >= 500
		pool := buildPool()
		side := newDiffSide(t, pool)
		ref := newDiffSide(t, pool)
		for _, s := range []*diffSide{side, ref} {
			s.dctx.StmtIDToQuery[1] = stmtStartup
			s.dctx.StmtIDToQuery[2] = stmtPerTest
			s.dctx.StmtIDToQuery[3] = stmtSess
			s.dctx.StmtIDToQuery[4] = stmtNext
			for _, id := range []uint32{1, 2, 3, 4} {
				s.dctx.PreparedStatements[id] = &mysql.StmtPrepareOkPacket{StatementID: id, NumParams: 1}
			}
			if inside {
				s.stage(winStart, winEnd)
			} else {
				s.stage(models.BaseTime, time.Time{})
				s.mm.SetCurrentTestWindow(time.Time{}, time.Time{})
			}
		}
		seqHadStrictRefusal := false
		for step, item := range steps {
			resp, ok, miss, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), item.req, side.mm, side.dctx, eng, false)
			refResp, refOK, _, refErr := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), item.req, ref.mm, ref.dctx, eng, true)
			if err != nil || refErr != nil {
				side.mm.Close()
				ref.mm.Close()
				t.Fatalf("Pass B seq %d step %d: err=%v refErr=%v", seq, step, err, refErr)
			}
			gotName := "not found"
			if ok && resp != nil {
				gotName = string(resp.Payload)
			}
			refName := "not found"
			if refOK && refResp != nil {
				refName = string(refResp.Payload)
			}
			if gotName != refName {
				side.mm.Close()
				ref.mm.Close()
				t.Fatalf("Pass B keyed vs fullScan mismatch seq %d step %d: keyed=%q fullScan=%q", seq, step, gotName, refName)
			}
			pos := seq*stepsPerSq + step
			wantName := frozenV389Palette[wantTable[pos]]
			if gotName != wantName {
				scope := "outside"
				if inside {
					scope = "inside"
				}
				switch {
				case gotName == "not found" && strings.Contains(miss, "strict_noise_reject"):
					seqHadStrictRefusal = true
					diffReasons[scope+"_strict_noise_reject"]++
				case gotName == "not found" && item.changed:
					seqHadStrictRefusal = true
					diffReasons[scope+"_changed_param_refused"]++
				case seqHadStrictRefusal:
					// An earlier call in this sequence was refused by strict mode
					// instead of consuming a fallback mock as v3.8.9 did, so this
					// later step sees that unconsumed mock still available.
					diffReasons[scope+"_downstream_of_earlier_strict_refusal"]++
				default:
					side.mm.Close()
					ref.mm.Close()
					t.Fatalf("Pass B unclassified diff vs v3.8.9 seq %d step %d (inside=%v changed=%v): got=%q want=%q miss=%s",
						seq, step, inside, item.changed, gotName, wantName, miss)
				}
			}
		}
		side.mm.Close()
		ref.mm.Close()
	}
	t.Logf("1,000-seq v3.8.9 frozen differential complete (Pass A: 0/5,000 diffs; Pass B keyed==fullScan 5,000/5,000, strict diffReasons=%v)", diffReasons)
}

// BenchmarkStrictOpt_RealisticNestedJSON_200_2000 measures keyed vs full-scan
// matching across 200 and 2,000 look-alike recordings carrying realistic nested
// JSON payloads with "variables" and "filter" objects (single live-body decode
// per strict call is separately asserted by
// TestAStrictCommandGivesTheEngineItsLiveBodyOnce).
func BenchmarkStrictOpt_RealisticNestedJSON_200_2000(b *testing.B) {
	const stmt = "SELECT id, payload FROM graphql_jobs WHERE op = ? AND body = ?"
	eng := replayer.StrictEngineForTest()

	mkBody := func(i int) string {
		return fmt.Sprintf(`{"variables":{"tenant":"acme-corp","page":%d,"ids":[101,202,303],"cursor":"cur-%06d"},"filter":{"status":"active","nested":{"region":"ap-south-1","tags":["a","b","c"],"seq":%d}}}`, i, i, i)
	}
	mkExec := func(stmtID uint32, sqlText, op, body string) mysql.Request {
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       stmtID,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: op},
					{Type: uint16(mysql.FieldTypeString), Value: body},
				},
			},
		}}
		if sqlText != "" {
			req.SetStoredQuery(sqlText)
		}
		return req
	}

	for _, n := range []int{200, 2000} {
		pool := make([]*models.Mock, n)
		ts := diffBase
		for i := 0; i < n; i++ {
			ts = ts.Add(time.Microsecond)
			pool[i] = diffMock(
				fmt.Sprintf("job-%04d", i),
				"c1",
				[]mysql.Request{mkExec(21, stmt, "ListOrders", mkBody(i))},
				ts,
				models.LifetimeSession,
				"config",
			)
		}
		target := mkExec(21, "", "ListOrders", mkBody(n-1))

		for _, fullScan := range []bool{false, true} {
			mode := "keyed"
			if fullScan {
				mode = "fullscan"
			}
			b.Run(fmt.Sprintf("n=%d/%s", n, mode), func(b *testing.B) {
				side := newDiffSide(b, pool)
				defer side.mm.Close()
				side.dctx.StmtIDToQuery[21] = stmt
				side.dctx.PreparedStatements[21] = &mysql.StmtPrepareOkPacket{StatementID: 21, NumParams: 2}
				side.stageNoWindow()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					resp, ok, _, err := replayer.MatchCommandForTest(context.Background(), zap.NewNop(), target, side.mm, side.dctx, eng, fullScan)
					if err != nil || !ok || resp == nil {
						b.Fatalf("n=%d fullScan=%v: match failed ok=%v err=%v", n, fullScan, ok, err)
					}
				}
			})
		}
	}
}
