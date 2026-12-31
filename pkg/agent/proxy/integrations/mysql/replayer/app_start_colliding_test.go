package replayer_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mysqlAppStartCollUUID(n int) string {
	h := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("mysql-startcoll-%d", n))))
	b := []byte(h)
	b[12] = '4'
	b[16] = 'a'
	s := string(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", s[:8], s[8:12], s[12:16], s[16:20], s[20:])
}

func TestMySQL_AppStartCollidingCounter_FourRules(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(time.Minute)

	makeSQL := func(callNo, cust string) string {
		body := fmt.Sprintf(`{"call_no":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, callNo, cust)
		return "SELECT value FROM settings WHERE JSON_CONTAINS('" + body + "', tag) LIMIT 1"
	}

	newMM := func(t *testing.T, mocks []*models.Mock, afterFirstTest bool) *proxy.MockManager {
		t.Helper()
		var names []string
		for _, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = true
			names = append(names, m.Name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: w1Start, End: w1End},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, w1End.Add(time.Hour))
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		if afterFirstTest {
			mm.ServeExactTest("test-1", nil)
			mm.ReleaseExactTest("test-1", w1End.Add(time.Hour))
		}
		return mm
	}

	cust1 := mysqlAppStartCollUUID(1)
	cust2 := mysqlAppStartCollUUID(2)
	custStranger := mysqlAppStartCollUUID(999)

	t.Run("own_row_served_before_first_test", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "start-c1", makeSQL("req-603000001", cust1), "own-1", base.Add(time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "start-c2", makeSQL("req-603000002", cust2), "own-2", base.Add(2*time.Millisecond), nil, nil)
		mm := newMM(t, []*models.Mock{m1, m2}, false)

		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveTestQueryReq(makeSQL("req-603000002", cust1)), mm, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !ok || resp == nil {
			t.Fatalf("expected own row start-c1 to be served before first test, got refused (%s)", miss)
		}
		if okp, isOK := resp.Message.(*mysql.OKPacket); !isOK || okp.Info != "own-1" {
			t.Fatalf("served resp %#v, want OKPacket.Info=own-1", resp.Message)
		}
	})

	t.Run("two_candidates_refused_before_first_test", func(t *testing.T) {
		m1a := mkTestMySQLQueryMock(t, "start-c1-a", makeSQL("req-603000001", cust1), "own-1a", base.Add(time.Millisecond), nil, nil)
		m1b := mkTestMySQLQueryMock(t, "start-c1-b", makeSQL("req-603000002", cust1), "own-1b", base.Add(2*time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "start-c2", makeSQL("req-603000003", cust2), "own-2", base.Add(3*time.Millisecond), nil, nil)
		mm := newMM(t, []*models.Mock{m1a, m1b, m2}, false)

		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveTestQueryReq(makeSQL("req-603000003", cust1)), mm, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("expected refusal when two candidates agree on WHO and differ only in colliding call_no, got %q", resp.Payload)
		}
	})

	t.Run("who_differs_refused_before_first_test", func(t *testing.T) {
		makeSQLStatus := func(callNo, cust, status string) string {
			body := fmt.Sprintf(`{"call_no":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":%q}]}`, callNo, cust, status)
			return "SELECT value FROM settings WHERE JSON_CONTAINS('" + body + "', tag) LIMIT 1"
		}
		m1 := mkTestMySQLQueryMock(t, "start-c1-closed", makeSQLStatus("req-603000001", cust1, "closed"), "own-1", base.Add(time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "start-c2-open", makeSQLStatus("req-603000002", cust2, "open"), "own-2", base.Add(2*time.Millisecond), nil, nil)
		mm := newMM(t, []*models.Mock{m1, m2}, false)

		// Live asks for cust1 (recorded in m1) with m2's exact call_no and status="open":
		// m1 differs in clear word "status", m2 differs in WHO "customer" (recorded value cust1).
		// Must refuse and never relax WHO field "customer".
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveTestQueryReq(makeSQLStatus("req-603000002", cust1, "open")), mm, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("expected refusal when WHO customer differs, got %q", resp.Payload)
		}
		_ = custStranger
	})

	t.Run("same_call_after_first_test_refused", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "start-c1", makeSQL("req-603000001", cust1), "own-1", base.Add(time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "start-c2", makeSQL("req-603000002", cust2), "own-2", base.Add(2*time.Millisecond), nil, nil)
		mm := newMM(t, []*models.Mock{m1, m2}, true)

		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveTestQueryReq(makeSQL("req-603000002", cust1)), mm, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("expected refusal after first test started, got %q", resp.Payload)
		}
	})
}
