package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_UnifiedLearn_StepBAndJSONContainerRefusal verifies the unified
// 422110c10cd6 contracts wired into MySQL:
//  1. Step (b): an exact read recording in another test answers before
//     learning with 0 marks persisted and without consuming the owning test's
//     recording.
//  2. Exclusive write recordings are never borrowed from another test.
//  3. JSON container vs plain text parameter drift refuses to learn.
func TestMySQL_UnifiedLearn_StepBAndJSONContainerRefusal(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("step_b_exact_other_test_read_answers_without_learning_or_consuming", func(t *testing.T) {
		const q = "SELECT label FROM catalog WHERE tag = ?"
		mOwn := nbSelectRowMock("m-stepb-own", q, []mysql.Parameter{nbStrParam("alpha")}, "label", "own-alpha", t0)
		mOther := nbSelectRowMock("m-stepb-other", q, []mysql.Parameter{nbStrParam("beta")}, "label", "other-beta", t0.Add(5*time.Minute))

		mm := makeFilledExactMySQLManager(t, "tc-stepb-1", []*models.Mock{mOwn, mOther}, []*models.Mock{mOwn}, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-stepb-1", Start: winStart, End: winEnd},
			{TestCase: "tc-stepb-2", Start: t0.Add(4 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		nbSetCleanInbound(mm)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{nbStrParam("beta")}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || !ok {
			t.Fatalf("Step (b) exact other-test read must be answered (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		rs, okRS := resp.Message.(*mysql.BinaryProtocolResultSet)
		if !okRS || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 || rs.Rows[0].Values[0].Value != "other-beta" {
			t.Fatalf("Step (b) returned wrong response: %#v; want other-beta", resp.Message)
		}
		nbAssertNoLearnedNoise(t, "step_b_exact_other_test_read", mm, mOwn, mOther)
		if mm.MockSpent(mOther.Name) {
			t.Fatalf("Step (b) must not consume borrowed other-test read mock %s", mOther.Name)
		}
	})

	t.Run("step_b_exact_other_pause_read_answers_without_learning", func(t *testing.T) {
		const q = "SELECT label FROM catalog WHERE tag = ?"
		mOwn := nbSelectRowMock("m-stepb-p-own", q, []mysql.Parameter{nbStrParam("alpha")}, "label", "own-alpha", t0)
		mPause := nbSelectRowMock("m-stepb-p-other", q, []mysql.Parameter{nbStrParam("gamma")}, "label", "pause-gamma", t0.Add(5*time.Minute))

		mm := makeFilledExactMySQLManager(t, "tc-stepb-p1", []*models.Mock{mOwn, mPause}, []*models.Mock{mOwn}, winStart, winEnd)
		nbSetCleanInbound(mm)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{nbStrParam("gamma")}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || !ok {
			t.Fatalf("Step (b) exact other-pause read must be answered (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		rs, okRS := resp.Message.(*mysql.BinaryProtocolResultSet)
		if !okRS || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 || rs.Rows[0].Values[0].Value != "pause-gamma" {
			t.Fatalf("Step (b) other-pause returned wrong response: %#v; want pause-gamma", resp.Message)
		}
		nbAssertNoLearnedNoise(t, "step_b_exact_other_pause_read", mm, mOwn, mPause)
	})

	t.Run("step_b_exclusive_write_never_borrowed_from_other_test", func(t *testing.T) {
		const q = "INSERT INTO catalog(tag) VALUES (?)"
		mOwn := mkAutoLearnExecMockWithAuth("m-stepb-w-own", q, []mysql.Parameter{nbStrParam("alpha")}, 101, t0, "shop", "root")
		mOther := mkAutoLearnExecMockWithAuth("m-stepb-w-other", q, []mysql.Parameter{nbStrParam("beta")}, 202, t0.Add(5*time.Minute), "shop", "root")

		mm := makeFilledExactMySQLManager(t, "tc-stepb-w1", []*models.Mock{mOwn, mOther}, []*models.Mock{mOwn}, winStart, winEnd)
		nbSetCleanInbound(mm)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{nbStrParam("beta")}, "shop", "root")
		resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && okRowsOf(resp) == 202 {
			t.Fatalf("exclusive write from another test (%s, rows=202) must NEVER be borrowed", mOther.Name)
		}
	})

	t.Run("json_container_vs_plain_text_refuses_to_learn", func(t *testing.T) {
		const q = "INSERT INTO docs(payload) VALUES (?)"
		mOwn := mkAutoLearnExecMockWithAuth("m-json-plain", q, []mysql.Parameter{nbStrParam(`{"status":"open"}`)}, 301, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-json-plain", []*models.Mock{mOwn}, []*models.Mock{mOwn}, winStart, winEnd)
		nbSetCleanInbound(mm)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{nbStrParam("closed")}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("JSON container vs plain text must refuse to learn")
		}
		nbAssertNoLearnedNoise(t, "json_container_vs_plain_text", mm, mOwn)
	})
}
