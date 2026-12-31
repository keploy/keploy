package proxy

import (
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestLearnDirty2044_2059_BackgroundRefusedOrUnansweredNeverTaintsOpenTest
// verifies 59 #3 (learnkit f69ed84ce202):
//   - An unanswered or refused background call with BackgroundHint=true inside
//     an open test (even with empty bgShapeKey == "") MUST NOT taint learnDirty.
//   - ZooKeeper 1-word ops ("Connect") and HBase "Multi <N> action(s)" /
//     "Get row=<liveRow>" produce stable non-empty BackgroundShapeKeys so a
//     background loop observed at startup never taints an open test.
//   - A non-background refusal inside an open test MUST still taint learnDirty.
func TestLearnDirty2044_2059_BackgroundRefusedOrUnansweredNeverTaintsOpenTest(t *testing.T) {
	t.Run("UnansweredBackgroundHint_EmptyKey_NeverTaintsOpenTest", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.transitionLearnWindow(true, true, nil)

		mm.NoteRefusedCallShape("", true)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("unanswered background call with isBackgroundHint=true and empty key must NOT taint open test")
		}
	})

	t.Run("RefusedBackgroundHint_WithShapeKey_NeverTaintsOpenTest", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.transitionLearnWindow(true, true, nil)

		mm.NoteRefusedCallShape("bg|get row=never-recorded-customer", true)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("refused background call with isBackgroundHint=true must NOT taint open test")
		}
	})

	t.Run("NonBackgroundRefusal_StillTaintsOpenTest", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.transitionLearnWindow(true, true, nil)

		mm.NoteRefusedCallShape("", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("non-background unkeyed refusal must still taint open test")
		}
	})

	t.Run("ZooKeeper_And_HBase_BackgroundShapeKeys_StableAcrossStartupAndOpenTest", func(t *testing.T) {
		zkConnect := models.BackgroundShapeKey("ZooKeeper", "", "", "Connect")
		if zkConnect == "" {
			t.Fatalf("ZooKeeper Connect must produce a non-empty BackgroundShapeKey")
		}
		hbMeta1 := models.BackgroundShapeKey("HBase", "", "", "Get table=hbase:meta row=cust-bg-never-1")
		hbMeta2 := models.BackgroundShapeKey("HBase", "", "", "Get table=hbase:meta row=cust-bg-never-2")
		if hbMeta1 == "" || hbMeta1 != hbMeta2 {
			t.Fatalf("table-qualified HBase Get must normalize to one stable BackgroundShapeKey; got %q vs %q", hbMeta1, hbMeta2)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		// Startup before test 1 sees ZK Connect and table-qualified HBase hbase:meta Get.
		mm.NoteRefusedCallShape(zkConnect, false)
		mm.NoteRefusedCallShape(hbMeta1, false)
		// Open test 1 sees repeated ZK Connect and HBase hbase:meta Get.
		mm.transitionLearnWindow(true, true, nil)
		mm.NoteRefusedCallShape(zkConnect, false)
		mm.NoteRefusedCallShape(hbMeta2, false)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("startup-proven ZooKeeper/HBase background calls must NOT taint open test")
		}
	})
}

func TestLearnDirty_B3_BackgroundKeyAndPauseParity(t *testing.T) {
	t.Run("B2_HBase_Tableless_And_ZK_TwoWord_Placeholder_NeverCollapseToVerbOnly", func(t *testing.T) {
		// Table-less HBase ops must NOT collapse to table-less global keys that
		// would let startup metadata traffic excuse foreground user-table refusals.
		if k := models.BackgroundShapeKey("HBase", "", "", "Get row=cust-bg-never-1"); k != "" {
			t.Fatalf("B2: table-less HBase Get row=... must return empty shape key, got %q", k)
		}
		if k := models.BackgroundShapeKey("HBase", "", "", "Multi 1 action(s)"); k != "" {
			t.Fatalf("B2: table-less HBase Multi must return empty shape key, got %q", k)
		}
		// Table-qualified HBase ops DO produce a table-scoped stable key.
		metaKey := models.BackgroundShapeKey("HBase", "", "", "Get table=hbase:meta row=r1")
		ordersKey := models.BackgroundShapeKey("HBase", "", "", "Get table=orders row=r2")
		if metaKey == "" || ordersKey == "" || metaKey == ordersKey {
			t.Fatalf("B2: table-qualified HBase keys must be non-empty and distinct per table; meta=%q orders=%q", metaKey, ordersKey)
		}
		// ZooKeeper 2-word op whose path normalizes to "{}" must NOT collapse to
		// verb-only "zookeeper|get" (only 1-word session ops like "Connect"/"Ping"
		// return a 1-word key).
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get 12345"); k != "" {
			t.Fatalf("B2: ZooKeeper 2-word placeholder target must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get /12345"); k != "" {
			t.Fatalf("S3: ZooKeeper slash-prefixed dynamic target Get /12345 must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get /"); k != "" {
			t.Fatalf("S3: ZooKeeper bare root target Get / must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get"); k != "" {
			t.Fatalf("S3: ZooKeeper 1-word CRUD verb Get must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Create"); k != "" {
			t.Fatalf("S3: ZooKeeper 1-word CRUD verb Create must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Delete"); k != "" {
			t.Fatalf("S3: ZooKeeper 1-word CRUD verb Delete must return empty key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Close"); k != "zookeeper|close" {
			t.Fatalf("S3: ZooKeeper 1-word Close must return zookeeper|close, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get /zookeeper/config"); k != "zookeeper|get /zookeeper/config" {
			t.Fatalf("S3: ZooKeeper concrete znode Get /zookeeper/config must keep key, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Connect"); k != "zookeeper|connect" {
			t.Fatalf("B2: ZooKeeper 1-word Connect must return zookeeper|connect, got %q", k)
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Ping"); k != "zookeeper|ping" {
			t.Fatalf("S3: ZooKeeper 1-word Ping must return zookeeper|ping, got %q", k)
		}
		// HBase L3: token-order independent (table= before region=) & no colon namespace conflation.
		hbOrder1 := models.BackgroundShapeKey("HBase", "", "", "Get region=r1 table=hbase:meta")
		hbOrder2 := models.BackgroundShapeKey("HBase", "", "", "Get table=hbase:meta region=r1")
		if hbOrder1 == "" || hbOrder1 != hbOrder2 {
			t.Fatalf("L3: HBase key must be token-order independent; got %q vs %q", hbOrder1, hbOrder2)
		}
		if k := models.BackgroundShapeKey("HBase", "", "", "Get region=orders_r1 row=r1"); k != "hbase|get region=orders_r1" {
			t.Fatalf("T2: HBase region-qualified key must be preserved; got %q", k)
		}
		hbNs1 := models.BackgroundShapeKey("HBase", "", "", "Get table=tenant:1001 row=r1")
		hbNs2 := models.BackgroundShapeKey("HBase", "", "", "Get table=tenant:2002 row=r2")
		if hbNs1 == "" || hbNs2 == "" || hbNs1 == hbNs2 {
			t.Fatalf("L3: distinct HBase namespaced tables must not conflate; got %q vs %q", hbNs1, hbNs2)
		}
		for _, badHB := range []string{"Get table=12345", "Get table={}", "Get table=/12345", "Get table=/"} {
			if k := models.BackgroundShapeKey("HBase", "", "", badHB); k != "" {
				t.Fatalf("S3/T2: HBase %q must return empty key, got %q", badHB, k)
			}
		}
		if k := models.BackgroundShapeKey("redis", "", "", "GET /12345"); k != "" {
			t.Fatalf("S3: default nonPath slash-dynamic GET /12345 must return empty key, got %q", k)
		}
		// Query-bearing placeholder paths must fail closed, while concrete
		// query-bearing paths keep their key; digit-ending names stay distinct.
		for _, tc := range []struct {
			proto, summary string
		}{
			{"ZooKeeper", "Get /12345?99999"},
			{"ZooKeeper", "Get /98765?11111"},
			{"ZooKeeper", "Get /?12345"},
			{"ZooKeeper", "Get //12345///"},
			{"ZooKeeper", "Get /customer1"},
			{"zk", "Set"},
			{"zk", "Exists"},
			{"HBase", "Get table=/12345?99999"},
			{"HBase", "Get table=12345 region=orders_r1"},
			{"HBase", "Get table=:::"},
			{"HBase", "Get table=:1001"},
			{"HBase", "Get table=1001:2002"},
			{"HBase", "Get region=/12345"},
			{"redis", "GET /12345?token=abc"},
		} {
			if k := models.BackgroundShapeKey(tc.proto, "", "", tc.summary); k != "" {
				t.Fatalf("R10 S1: %s %q must return empty key, got %q", tc.proto, tc.summary, k)
			}
		}
		if k := models.BackgroundShapeKey("ZooKeeper", "", "", "Get /zookeeper/config?watch=1"); k == "" {
			t.Fatalf("R10 S1: concrete znode with query must keep non-empty key")
		}
		zkC1 := models.BackgroundShapeKey("ZooKeeper", "", "", "Get customer1")
		zkC3 := models.BackgroundShapeKey("ZooKeeper", "", "", "Get customer3")
		if zkC1 == "" || zkC3 == "" || zkC1 == zkC3 {
			t.Fatalf("R10: digit-ending bare ZK targets must stay distinct; got %q vs %q", zkC1, zkC3)
		}
		hbC1 := models.BackgroundShapeKey("HBase", "", "", "Get table=customer1 row=r1")
		hbC3 := models.BackgroundShapeKey("HBase", "", "", "Get table=customer3 row=r2")
		if hbC1 == "" || hbC3 == "" || hbC1 == hbC3 {
			t.Fatalf("R10: digit-ending HBase tables must stay distinct; got %q vs %q", hbC1, hbC3)
		}
	})

	t.Run("S1_S2_PauseWindow_AlwaysFailsClosedAndStripsConsumedAutoLearn", func(t *testing.T) {
		zkConnect := models.BackgroundShapeKey("ZooKeeper", "", "", "Connect")
		mm := NewMockManager(nil, nil, zap.NewNop())
		// Startup before test 1 notes ZK Connect and mutating HTTP shape.
		mm.NoteRefusedCallShape(zkConnect, false)
		mm.NoteRefusedCallShape(models.BackgroundShapeKey("http", "", "", "POST http://svc/orders"), false)
		// Open test 1 then close into PresentPause.
		mm.transitionLearnWindow(true, true, nil)
		mm.transitionLearnWindow(false, false, nil)
		_ = mm.recordConsume(models.MockState{
			Name:             "m-pause-s1",
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{"body.region": {}},
			AutoLearnedNoise: "body.region",
		}, 0, true)

		// Pause refusal is NEVER excused as background (even with isBackgroundHint=true
		// or startupBgShapes): it taints learnDirty and strips curPauseConsumed.
		mm.NoteRefusedCallShape(zkConnect, true)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("S1/S2: pause refusal must fail closed (taint learnDirty)")
		}
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == "m-pause-s1" && (len(st.ReqBodyNoise) > 0 || st.AutoLearnedNoise != "") {
				t.Fatalf("S1/S2: pause refusal must strip curPauseConsumed auto-learned marks; got %+v", st)
			}
		}

		// Real Proxy.SendError -> missBackgroundShapeKey entry point with ParserError (T2 Row 17).
		mmProxy := NewMockManager(nil, nil, zap.NewNop())
		mmProxy.NoteRefusedCallShape(zkConnect, false)
		mmProxy.transitionLearnWindow(true, true, nil)
		mmProxy.CloseActiveTestWindow()
		_ = mmProxy.recordConsume(models.MockState{
			Name:             "m-pause-proxy-senderr",
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{"body.region": {}},
			AutoLearnedNoise: "body.region",
		}, 0, true)
		p := &Proxy{
			logger:      zap.NewNop(),
			mockManager: mmProxy,
			errChannel:  make(chan error, 8),
		}
		pErr := models.ParserError{
			ParserErrorType: models.ErrMockNotFound,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "ZooKeeper",
				ActualSummary: "Connect",
				Background:    true,
			},
		}
		shapeKey, bgHint := missBackgroundShapeKey(pErr)
		if shapeKey != "zookeeper|connect" || !bgHint {
			t.Fatalf("T2: missBackgroundShapeKey must extract ZooKeeper Connect + bgHint; got key=%q hint=%v", shapeKey, bgHint)
		}
		p.SendError(pErr)
		if !mmProxy.IsLearnWindowDirty() {
			t.Fatalf("T2: Proxy.SendError in pause must fail closed (taint learnDirty)")
		}
		for _, st := range mmProxy.GetConsumedMocks() {
			if st.Name == "m-pause-proxy-senderr" && (len(st.ReqBodyNoise) > 0 || st.AutoLearnedNoise != "") {
				t.Fatalf("T2: Proxy.SendError in pause must strip curPauseConsumed auto-learned marks; got %+v", st)
			}
		}

		// Concurrent -race safety: pause NoteRefusedCallShape + recordConsume + CloseActiveTestWindow (T2 Row 16).
		mmRace := NewMockManager(nil, nil, zap.NewNop())
		mmRace.NoteRefusedCallShape(zkConnect, false)
		mmRace.transitionLearnWindow(true, true, nil)
		mmRace.CloseActiveTestWindow()
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				switch id % 3 {
				case 0:
					mmRace.NoteRefusedCallShape(zkConnect, id%2 == 0)
				case 1:
					_ = mmRace.recordConsume(models.MockState{
						Name:             "m-pause-race",
						Kind:             models.HTTP,
						ReqBodyNoise:     map[string][]string{"body.region": {}},
						AutoLearnedNoise: "body.region",
					}, 0, true)
				default:
					_ = mmRace.IsLearnWindowDirty()
				}
			}(i)
		}
		wg.Wait()
	})
}
