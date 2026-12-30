package generic_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type c6DeliveredFakesDB struct {
	*proxy.MockManager
	fakes *mocknoise.DeliveredFakes
}

func (d *c6DeliveredFakesDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return d.fakes
}

func (d *c6DeliveredFakesDB) BaseMockDb() integrations.MockMemDb {
	return d.MockManager
}

func wrapC6DeliveredFakes(mm *proxy.MockManager, vals ...string) integrations.MockMemDb {
	fakes := mocknoise.NewDeliveredFakes()
	for _, v := range vals {
		fakes.AddLiteral(v)
	}
	return &c6DeliveredFakesDB{MockManager: mm, fakes: fakes}
}

// TestGeneric_ListTagFix_OpenTest_UnmarkedAndMasked verifies that multi-item
// JSON lists sharing one field name (e.g. "body.tags[]") cancel equal items
// 1-for-1 before judging the remaining differing values via SetLiveEntries +
// RefusesField: an order number beside a fixed tag ("order-paid") is served in
// both unmarked and masked open-test calls, while a never-recorded customer
// beside a fixed tag ("vip") is refused.
func TestGeneric_ListTagFix_OpenTest_UnmarkedAndMasked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recT0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recT1 := time.Date(2026, 12, 29, 10, 1, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)

	t.Run("order_tag_beside_fixed_word_served_masked_and_unmarked", func(t *testing.T) {
		for _, masked := range []bool{false, true} {
			name := "unmarked"
			if masked {
				name = "masked"
			}
			t.Run(name, func(t *testing.T) {
				var rec1, rec2, live1, live2 string
				if masked {
					rec1 = `{"op":"write","email":"mask-a@example.test","tags":["order-1001","order-paid"]}`
					rec2 = `{"op":"write","email":"mask-b@example.test","tags":["order-1002","order-paid"]}`
					live1 = `{"op":"write","email":"fake-live-1@example.test","tags":["order-4821","order-paid"]}`
					live2 = `{"op":"write","email":"fake-live-2@example.test","tags":["order-4822","order-paid"]}`
				} else {
					rec1 = `{"op":"write","tags":["order-1001","order-paid"]}`
					rec2 = `{"op":"write","tags":["order-1002","order-paid"]}`
					live1 = `{"op":"write","tags":["order-4821","order-paid"]}`
					live2 = `{"op":"write","tags":["order-4822","order-paid"]}`
				}
				m1 := mkC5BinMock("tag-1", []byte(rec1), []byte("OK-1"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
				m2 := mkC5BinMock("tag-2", []byte(rec2), []byte("OK-2"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
				if masked {
					m1.Spec.Metadata["keployPII"] = "1"
					m1.Spec.Metadata["keployPIIFields"] = "email: body.email"
					m2.Spec.Metadata["keployPII"] = "1"
					m2.Spec.Metadata["keployPIIFields"] = "email: body.email"
				}
				own := []*models.Mock{m1, m2}
				windows := []models.TestWindow{
					{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
				}
				mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, own)
				var db integrations.MockMemDb = mm
				if masked {
					db = wrapC6DeliveredFakes(mm, "fake-live-1@example.test", "fake-live-2@example.test")
				}
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(live1)}, db)
				if err1 != nil || !ok1 || string(decodeMockRespBytes(t, resp1)) != "OK-1" {
					t.Fatalf("listtagfix (%s) call 1: want OK-1, got ok=%v %q err=%v", name, ok1, string(decodeMockRespBytes(t, resp1)), err1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(live2)}, db)
				if err2 != nil || !ok2 || string(decodeMockRespBytes(t, resp2)) != "OK-2" {
					t.Fatalf("listtagfix (%s) call 2: want OK-2, got ok=%v %q err=%v", name, ok2, string(decodeMockRespBytes(t, resp2)), err2)
				}
			})
		}
	})

	t.Run("never_recorded_customer_beside_fixed_vip_tag_refused", func(t *testing.T) {
		mPrevA := mkC5BinMock("prev-a", []byte(`{"op":"write","email":"mask-p@example.test","tags":["cust-A","vip"]}`), []byte("OK-P"), recT0.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mA1 := mkC5BinMock("own-a1", []byte(`{"op":"write","email":"mask-a1@example.test","tags":["cust-A","vip"]}`), []byte("OK-A1"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mA2 := mkC5BinMock("own-a2", []byte(`{"op":"write","email":"mask-a2@example.test","tags":["cust-A","vip"]}`), []byte("OK-A2"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
		mB1 := mkC5BinMock("own-b1", []byte(`{"op":"write","email":"mask-b1@example.test","tags":["cust-B","vip"]}`), []byte("OK-B1"), recT1.Add(30*time.Millisecond), models.LifetimePerTest, true)
		all := []*models.Mock{mPrevA, mA1, mA2, mB1}
		for _, m := range all {
			m.Spec.Metadata["keployPII"] = "1"
			m.Spec.Metadata["keployPIIFields"] = "email: body.email"
		}
		own := []*models.Mock{mA1, mA2, mB1}
		windows := []models.TestWindow{
			{TestCase: "test-0", Start: recT0, End: recT0.Add(5 * time.Second)},
			{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
		}
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)
		db := wrapC6DeliveredFakes(mm, "fake-c@example.test")
		okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","email":"fake-c@example.test","tags":["cust-C","vip"]}`)}, db)
		if errC != nil || okC {
			t.Fatalf("never-recorded cust-C beside fixed vip tag must refuse, got ok=%v %q err=%v", okC, string(decodeMockRespBytes(t, respC)), errC)
		}
	})

	t.Run("longer_live_list_beside_masked_email_refused", func(t *testing.T) {
		mPrevA := mkC5BinMock("prev-a-long", []byte(`{"op":"write","email":"mask-pa@example.test","tags":["cust-A","vip"]}`), []byte("OK-PA"), recT0.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mPrevA.Noise = []string{"^mask-pa@example.test$"}
		mA1 := mkC5BinMock("own-a1-long", []byte(`{"op":"write","email":"mask-a1@example.test","tags":["cust-A","vip"]}`), []byte("OK-A1"), recT1.Add(10*time.Millisecond), models.LifetimePerTest, true)
		mA1.Noise = []string{"^mask-a1@example.test$"}
		mB1 := mkC5BinMock("own-b1-long", []byte(`{"op":"write","email":"mask-b1@example.test","tags":["cust-B","vip"]}`), []byte("OK-B1"), recT1.Add(20*time.Millisecond), models.LifetimePerTest, true)
		mB1.Noise = []string{"^mask-b1@example.test$"}
		all := []*models.Mock{mPrevA, mA1, mB1}
		for _, m := range all {
			m.Spec.Metadata["keployPII"] = "1"
			m.Spec.Metadata["keployPIINoise"] = "1"
			m.Spec.Metadata["keployPIIFields"] = "email: body.email"
		}
		own := []*models.Mock{mA1, mB1}
		windows := []models.TestWindow{
			{TestCase: "test-0", Start: recT0, End: recT0.Add(5 * time.Second)},
			{TestCase: "test-1", Start: recT1, End: recT1.Add(5 * time.Second)},
		}
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-1", recT1, recT1.Add(5*time.Second), own, nil, all)
		db := wrapC6DeliveredFakes(mm, "fake-long@example.test")
		okLong, respLong, errLong := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","email":"fake-long@example.test","tags":["cust-A","vip","cust-C"]}`)}, db)
		if errLong != nil || okLong {
			t.Fatalf("longer live list [cust-A,vip,cust-C] beside masked email must refuse subset [cust-A,vip], got ok=%v %q err=%v", okLong, string(decodeMockRespBytes(t, respLong)), errLong)
		}
	})

	t.Run("pause_rule2_spent_marked_true_never_takes_marked_false", func(t *testing.T) {
		pT := recT0.Add(30 * time.Second)
		mTrue := mkC5BinMock("pause-flag-true", []byte(`{"op":"write","flag":true}`), []byte("FLAG-TRUE"), pT, models.LifetimeSession, false)
		mTrue.Spec.ReqBodyNoise = map[string][]string{"body.flag": {"true"}}
		mFalse := mkC5BinMock("pause-flag-false", []byte(`{"op":"write","flag":false}`), []byte("FLAG-FALSE"), pT.Add(10*time.Millisecond), models.LifetimeSession, false)
		mFalse.Spec.ReqBodyNoise = map[string][]string{"body.flag": {"false"}}
		t1Mark := mkC5BinMock("t1-flag-mark", []byte("T1\n"), []byte("OK\n"), recT0, models.LifetimePerTest, true)
		t2Mark := mkC5BinMock("t2-flag-mark", []byte("T2\n"), []byte("OK\n"), recT1, models.LifetimePerTest, true)
		all := []*models.Mock{t1Mark, mTrue, mFalse, t2Mark}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: recT0, End: recT0.Add(5 * time.Second)},
			{TestCase: "test-2", Start: recT1, End: recT1.Add(5 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				m := m
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.GENERIC {
				return nil
			}
			for _, m := range all {
				m := m
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mTrue, mFalse}, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mTrue.Name, mFalse.Name}, nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("after-test-1", []string{mTrue.Name, mFalse.Name})

		// First live call with flag:true spends mTrue.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","flag":true}`)}, mm)
		if err1 != nil || !ok1 || string(decodeMockRespBytes(t, resp1)) != "FLAG-TRUE" {
			t.Fatalf("first pause flag:true must serve FLAG-TRUE, got ok=%v %q err=%v", ok1, string(decodeMockRespBytes(t, resp1)), err1)
		}
		// Second live call with flag:true MUST NOT steal marked mFalse (Rule 2).
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"write","flag":true}`)}, mm)
		if err2 != nil || (ok2 && string(decodeMockRespBytes(t, resp2)) == "FLAG-FALSE") {
			t.Fatalf("spent marked flag:true in pause must NEVER steal marked FLAG-FALSE, got ok=%v %q err=%v", ok2, string(decodeMockRespBytes(t, resp2)), err2)
		}
	})
}

// TestGeneric_OwnID_MaskedFreshCustomerRefusedAndOwnServedInOrder verifies
// both Generic JSON and SQL Server Case D behavior: a never-recorded customer
// ("fresh-m") carrying a delivered PII fake is refused without spending the
// test's own recordings ("own-m"), which then answer in exact recorded order.
func TestGeneric_OwnID_MaskedFreshCustomerRefusedAndOwnServedInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recT := time.Date(2026, 12, 29, 10, 5, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 5, 0, 0, time.UTC)

	t.Run("generic_json", func(t *testing.T) {
		var own []*models.Mock
		for i := 1; i <= 5; i++ {
			email := fmt.Sprintf("mask-own-%d@example.test", i)
			req := fmt.Sprintf(`{"op":"write","customer":"own-m","email":%q,"seq":%d}`, email, i)
			m := mkC5BinMock(fmt.Sprintf("own-%d", i), []byte(req), []byte(fmt.Sprintf("OWN-%d", i)), recT.Add(time.Duration(i*10)*time.Millisecond), models.LifetimePerTest, true)
			m.Noise = []string{"^" + email + "$"}
			m.Spec.Metadata["keployPII"] = "1"
			m.Spec.Metadata["keployPIINoise"] = "1"
			m.Spec.Metadata["keployPIIFields"] = "email: body.email"
			own = append(own, m)
		}
		windows := []models.TestWindow{{TestCase: "test-11", Start: recT, End: recT.Add(5 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-11", recT, recT.Add(5*time.Second), own, nil, own)
		db := wrapC6DeliveredFakes(mm, "fake-fresh@example.test", "fake-own@example.test")

		freshReq := `{"op":"write","customer":"fresh-m","email":"fake-fresh@example.test","seq":1}`
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(freshReq)}, db); err != nil || ok {
			t.Fatalf("generic fresh-m must refuse, got ok=%v %q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		for i := 1; i <= 5; i++ {
			ownReq := fmt.Sprintf(`{"op":"write","customer":"own-m","email":"fake-own@example.test","seq":%d}`, i)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(ownReq)}, db)
			want := fmt.Sprintf("OWN-%d", i)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want {
				t.Fatalf("generic own-m call %d: want %q, got ok=%v %q err=%v", i, want, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}
	})

	t.Run("sql_server", func(t *testing.T) {
		var own []*models.Mock
		for i := 1; i <= 5; i++ {
			email := fmt.Sprintf("mask-own-%d@example.test", i)
			sql := fmt.Sprintf("INSERT INTO orders (customer, email, seq) VALUES ('own-m', '%s', %d)", email, i)
			m := mkC5BinMock(fmt.Sprintf("sql-own-%d", i), buildTDSSQLBatchPacketC5(sql), mkTDSDoneRowCountResp(uint64(i)), recT.Add(time.Duration(i*10)*time.Millisecond), models.LifetimePerTest, true)
			m.Noise = []string{"^" + email + "$"}
			m.Spec.Metadata["keployPII"] = "1"
			m.Spec.Metadata["keployPIINoise"] = "1"
			m.Spec.Metadata["keployPIIFields"] = "email: lit.1"
			own = append(own, m)
		}
		windows := []models.TestWindow{{TestCase: "test-11", Start: recT, End: recT.Add(5 * time.Second)}}
		mm := newC5OpenTestManager(t, logger, liveNow, windows, "test-11", recT, recT.Add(5*time.Second), own, nil, own)
		db := wrapC6DeliveredFakes(mm, "fake-fresh@example.test", "fake-own@example.test")

		freshSQL := buildTDSSQLBatchPacketC5("INSERT INTO orders (customer, email, seq) VALUES ('fresh-m', 'fake-fresh@example.test', 1)")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{freshSQL}, db); err != nil || ok {
			t.Fatalf("sqlserver fresh-m must refuse, got ok=%v err=%v", ok, err)
		}
		for i := 1; i <= 5; i++ {
			ownSQL := buildTDSSQLBatchPacketC5(fmt.Sprintf("INSERT INTO orders (customer, email, seq) VALUES ('own-m', 'fake-own@example.test', %d)", i))
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ownSQL}, db)
			if err != nil || !ok {
				t.Fatalf("sqlserver own-m call %d: want confirmed, got ok=%v err=%v", i, ok, err)
			}
		}
	})
}

// TestGeneric_PauseMasked_CacheReuseBoundedRangeLoads verifies that repeated
// between-test calls against a large PII-masked pool reuse the cached whole-set
// summary via RecordedSetRanger without copying or rescanning the full pool on
// every candidate.
func TestGeneric_PauseMasked_CacheReuseBoundedRangeLoads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	const poolN = 200
	bg := make([]*models.Mock, 0, poolN)
	poolNames := make([]string, 0, poolN)
	for i := 0; i < poolN; i++ {
		cust := fmt.Sprintf("cust-%04d", i%50)
		email := fmt.Sprintf("mask-%04d@example.test", i)
		req := fmt.Sprintf(`{"op": "get", "customer": %q, "email": %q}`+"\n", cust, email)
		m := mkC5BinMock(fmt.Sprintf("pause-mail-%04d", i), []byte(req), []byte(fmt.Sprintf("ANS-%04d", i)), t0.Add(time.Duration(i+10)*time.Second), models.LifetimeSession, false)
		m.Noise = []string{"^" + email + "$"}
		m.Spec.Metadata["keployPII"] = "1"
		m.Spec.Metadata["keployPIIFields"] = "email: body.email"
		bg = append(bg, m)
		poolNames = append(poolNames, m.Name)
	}
	t1Mark := mkC5BinMock("t1-mark", []byte("T1\n"), []byte("OK\n"), t0, models.LifetimePerTest, true)
	t2Mark := mkC5BinMock("t2-mark", []byte("T2\n"), []byte("OK\n"), t0.Add(5*time.Minute), models.LifetimePerTest, true)
	all := append([]*models.Mock{t1Mark, t2Mark}, bg...)

	var rangeCalls atomic.Int64
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(5 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(5*time.Minute + 5*time.Second)},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeCalls.Add(1)
		for _, m := range all {
			m := m
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.GENERIC {
			return nil
		}
		rangeCalls.Add(1)
		for _, m := range all {
			m := m
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{t1Mark, t2Mark}, bg, t0, t0.Add(6*time.Minute))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	_ = integrations.OutsideTestView(mm)

	for i := 0; i < 20; i++ {
		live := fmt.Sprintf(`{"op": "get", "customer": "stranger-%04d", "email": "live-%04d@example.test"}`+"\n", i, i)
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(live)}, mm)
		if err != nil || ok {
			t.Fatalf("stranger %d must refuse, got ok=%v err=%v", i, ok, err)
		}
	}
	if got := rangeCalls.Load(); got > 4 {
		t.Fatalf("expected bounded whole-set range loads (<=4) across 20 masked pause misses, got %d", got)
	}
}
