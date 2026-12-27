package generic_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeGenericCappedOriginSnapshot(t *testing.T, base time.Time) *integrations.OriginIndexSnapshot {
	t.Helper()
	b := integrations.NewOriginIndexBuilderWithLimit(1024)
	b.AddMock(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "gen-cap-prefix-known",
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/known"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"known_id":"77777777-7777-4777-8777-777777777777"}`},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Microsecond),
		},
	}, "")
	var sb strings.Builder
	sb.WriteString(`{"ids":[`)
	for j := 0; j < 200; j++ {
		if j > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"gencap%06d"`, j)
	}
	sb.WriteString(`]}`)
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		b.AddMock(&models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("gen-cap-trip-%d", i),
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://127.0.0.1/c/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: sb.String()},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Microsecond),
			},
		}, "")
	}
	snap := b.Freeze()
	if !snap.Incomplete() || !snap.BudgetExceeded() {
		t.Fatalf("expected budget-exceeded incomplete snapshot, got incomplete=%v exceeded=%v", snap.Incomplete(), snap.BudgetExceeded())
	}
	return snap
}

// TestGeneric_OriginIndexBudgetCap_OutsideClockPollsAndUUID verifies that once
// the origin index stops at its build-table cap, Generic/Redis-style between-
// tests timer polls and prbatch's four rows stay served through the real
// MockManager store while partial-prefix known values stay refused.
func TestGeneric_OriginIndexBudgetCap_OutsideClockPollsAndUUID(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	w1Start, w1End := recBase.Add(20*time.Second), recBase.Add(30*time.Second)
	cappedSnap := makeGenericCappedOriginSnapshot(t, recBase)

	mkMock := func(name string, lifetime models.Lifetime, ts time.Time, req, resp []byte) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
		}
	}

	decodeResp := func(t *testing.T, resp []models.Payload) string {
		t.Helper()
		if len(resp) == 0 || len(resp[0].Message) == 0 {
			return ""
		}
		b, err := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if err != nil {
			t.Fatalf("decode resp: %v", err)
		}
		return string(b)
	}

	t.Run("outbox_timer_polls_under_capped_index", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		recTimes := []string{"2026-12-25T10:00:31Z", "2026-12-25T10:00:32Z", "2026-12-25T10:00:33Z"}
		liveTimes := []string{"2026-12-26T10:00:31Z", "2026-12-26T10:00:32Z", "2026-12-26T10:00:33Z"}
		wants := []string{"poll-1", "poll-2", "poll-3"}

		var mocks []*models.Mock
		var names []string
		for i, rt := range recTimes {
			ts := w1End.Add(time.Duration(i+1) * time.Second)
			m := mkMock(fmt.Sprintf("gen-outbox-%d", i+1), models.LifetimeSession, ts,
				[]byte("POLL outbox "+pad+" "+rt), []byte(wants[i]))
			mocks = append(mocks, m)
			names = append(names, m.Name)
		}

		var curLiveNow atomic.Int64
		curLiveNow.Store(liveNow.Add(31 * time.Second).UnixNano())
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Unix(0, curLiveNow.Load()).UTC(), true })
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		for i, lt := range liveTimes {
			curLiveNow.Store(liveNow.Add(time.Duration(31+i) * time.Second).UnixNano())
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("POLL outbox " + pad + " " + lt)}, mm)
			if err != nil || !ok || decodeResp(t, resp) != wants[i] {
				t.Fatalf("generic outbox poll %d (%s): want %s, got ok=%v resp=%q err=%v", i+1, lt, wants[i], ok, decodeResp(t, resp), err)
			}
		}
	})

	t.Run("prbatch_four_rows_under_capped_index", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		// Row (3): between-tests write with fresh UUID -> served; partial-prefix known UUID -> known outside tests.
		bw := mkMock("gen-bw", models.LifetimeSession, w1End.Add(5*time.Second),
			[]byte("WRITE outbox_log "+pad+" 550e8400-e29b-41d4-a716-446655440010"), []byte("bw-ok"))
		mmOut := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOut.Close)
		mmOut.SetExactMatching(true)
		mmOut.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mmOut.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		mmOut.SetMocksWithWindow(nil, []*models.Mock{bw}, models.BaseTime, recBase.Add(time.Hour))
		mmOut.ServeExactPool(models.PoolKeyNone, []string{bw.Name})
		optsOut := integrations.DynamicValOptions(mmOut, w1End)
		if v, _, _ := dynamicval.MatchValueVerdict("550e8400-e29b-41d4-a716-446655440010", "77777777-7777-4777-8777-777777777777", optsOut); v != dynamicval.VerdictDifferent {
			t.Fatalf("outside test: partial-prefix known UUID verdict = %v, want VerdictDifferent", v)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(),
			[][]byte{[]byte("WRITE outbox_log " + pad + " 6ba7b810-9dad-41d1-80b4-500000000010")}, mmOut); err != nil || !ok || decodeResp(t, resp) != "bw-ok" {
			t.Fatalf("row 3 (between-tests fresh UUID write): want bw-ok, got ok=%v resp=%q err=%v", ok, decodeResp(t, resp), err)
		}

		// Rows (1), (2), (4) inside open test.
		ownRead := mkMock("gen-own-read", models.LifetimePerTest, w1Start.Add(time.Second),
			[]byte("GET own "+pad+" item-1000001"), []byte("own-ok"))
		ownOne := mkMock("gen-own-one", models.LifetimePerTest, w1Start.Add(2*time.Second),
			[]byte("SET audit "+pad+" 550e8400-e29b-41d4-a716-446655440001"), []byte("one-ok"))
		ownTwoA := mkMock("gen-own-two-a", models.LifetimePerTest, w1Start.Add(3*time.Second),
			[]byte("SET ledger "+pad+" 550e8400-e29b-41d4-a716-446655440002"), []byte("two-a-ok"))
		ownTwoB := mkMock("gen-own-two-b", models.LifetimePerTest, w1Start.Add(4*time.Second),
			[]byte("SET ledger "+pad+" 550e8400-e29b-41d4-a716-446655440003"), []byte("two-b-ok"))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		ownMocks := []*models.Mock{ownRead, ownOne, ownTwoA, ownTwoB}
		mm.SetMocksWithWindow(ownMocks, nil, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactTest("t1", ownMocks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET own " + pad + " item-1000001")}, mm); err != nil || !ok || decodeResp(t, resp) != "own-ok" {
			t.Fatalf("row 4 (own equal read): want own-ok, got ok=%v resp=%q err=%v", ok, decodeResp(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET audit " + pad + " 6ba7b810-9dad-41d1-80b4-500000000001")}, mm); err != nil || !ok || decodeResp(t, resp) != "one-ok" {
			t.Fatalf("row 1 (own 1-rec fresh UUID): want one-ok, got ok=%v resp=%q err=%v", ok, decodeResp(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET ledger " + pad + " 6ba7b810-9dad-41d1-80b4-500000000002")}, mm); err != nil || !ok || decodeResp(t, resp) != "two-a-ok" {
			t.Fatalf("row 2a (own 2-rec fresh UUID #1): want two-a-ok, got ok=%v resp=%q err=%v", ok, decodeResp(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET ledger " + pad + " 6ba7b810-9dad-41d1-80b4-500000000003")}, mm); err != nil || !ok || decodeResp(t, resp) != "two-b-ok" {
			t.Fatalf("row 2b (own 2-rec fresh UUID #2): want two-b-ok, got ok=%v resp=%q err=%v", ok, decodeResp(t, resp), err)
		}
	})
}
