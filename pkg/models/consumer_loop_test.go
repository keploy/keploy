package models

import (
	"reflect"
	"testing"
	"time"
)

func TestRegisterConsumerLoopAndGeneration(t *testing.T) {
	before := MockRulesGeneration()
	unreg := RegisterConsumerLoop(KAFKA, func(m *Mock) ConsumerLoopInfo {
		switch m.Spec.Metadata["op"] {
		case "fetch":
			return ConsumerLoopInfo{Role: ConsumerLoopPoll, ClientID: m.Spec.Metadata["cid"]}
		case "commit":
			return ConsumerLoopInfo{Role: ConsumerLoopBookkeeping, ClientID: m.Spec.Metadata["cid"]}
		case "produce":
			return ConsumerLoopInfo{Role: ConsumerLoopProduce, ClientID: m.Spec.Metadata["cid"]}
		default:
			return ConsumerLoopInfo{}
		}
	})
	if MockRulesGeneration() <= before {
		t.Fatal("RegisterConsumerLoop did not advance MockRulesGeneration")
	}

	fetch := &Mock{Name: "f", Kind: KAFKA, Spec: MockSpec{Metadata: map[string]string{"op": "fetch", "cid": "c1"}}}
	commit := &Mock{Name: "c", Kind: KAFKA, Spec: MockSpec{Metadata: map[string]string{"op": "commit", "cid": "c1"}}}
	produce := &Mock{Name: "p", Kind: KAFKA, Spec: MockSpec{Metadata: map[string]string{"op": "produce", "cid": "p1"}}}
	httpMock := &Mock{Name: "h", Kind: HTTP, Spec: MockSpec{Metadata: map[string]string{"op": "fetch", "cid": "c1"}}}

	if got := ConsumerLoopOf(fetch); got != (ConsumerLoopInfo{Role: ConsumerLoopPoll, ClientID: "c1"}) || !IsConsumerLoopCall(fetch) {
		t.Fatalf("fetch ConsumerLoopOf = %+v, IsConsumerLoopCall=%v", got, IsConsumerLoopCall(fetch))
	}
	if got := ConsumerLoopOf(commit); got != (ConsumerLoopInfo{Role: ConsumerLoopBookkeeping, ClientID: "c1"}) || !IsConsumerLoopCall(commit) {
		t.Fatalf("commit ConsumerLoopOf = %+v, IsConsumerLoopCall=%v", got, IsConsumerLoopCall(commit))
	}
	if got := ConsumerLoopOf(produce); got != (ConsumerLoopInfo{Role: ConsumerLoopProduce, ClientID: "p1"}) || IsConsumerLoopCall(produce) {
		t.Fatalf("produce ConsumerLoopOf = %+v, IsConsumerLoopCall=%v; produce must never be IsConsumerLoopCall", got, IsConsumerLoopCall(produce))
	}
	if got := ConsumerLoopOf(httpMock); got.Role != ConsumerLoopNone || IsConsumerLoopCall(httpMock) {
		t.Fatalf("httpMock ConsumerLoopOf = %+v; want none", got)
	}
	if got := ConsumerLoopOf(nil); got.Role != ConsumerLoopNone || IsConsumerLoopCall(nil) {
		t.Fatalf("nil ConsumerLoopOf = %+v; want none", got)
	}

	mid := MockRulesGeneration()
	unreg()
	if MockRulesGeneration() <= mid {
		t.Fatal("unregister did not advance MockRulesGeneration")
	}
	if IsConsumerLoopCall(fetch) {
		t.Fatal("fetch still classified after unregister")
	}
}

func TestDeriveWindowMappingsWithBackgroundConsumerLoop(t *testing.T) {
	t.Cleanup(RegisterConsumerLoop(KAFKA, func(m *Mock) ConsumerLoopInfo {
		switch m.Spec.Metadata["op"] {
		case "fetch":
			return ConsumerLoopInfo{Role: ConsumerLoopPoll, ClientID: m.Spec.Metadata["cid"]}
		case "commit":
			return ConsumerLoopInfo{Role: ConsumerLoopBookkeeping, ClientID: m.Spec.Metadata["cid"]}
		case "produce":
			return ConsumerLoopInfo{Role: ConsumerLoopProduce, ClientID: m.Spec.Metadata["cid"]}
		default:
			return ConsumerLoopInfo{}
		}
	}))
	t.Cleanup(RegisterIdleAnswer(KAFKA, func(m *Mock) bool {
		return m.Spec.Metadata["idle"] == "true"
	}))
	t.Cleanup(RegisterAnswerPlaced(KAFKA, func(m *Mock) bool {
		return m.Spec.Metadata["op"] == "fetch" && m.Spec.Metadata["idle"] != "true"
	}))

	base := time.Unix(1_800_000_000, 0)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	mkMock := func(name string, kind Kind, op, cid string, idle bool, reqMs, resMs int) *Mock {
		meta := map[string]string{"type": "mocks", "op": op, "cid": cid}
		if idle {
			meta["idle"] = "true"
		}
		return &Mock{
			Name: name,
			Kind: kind,
			Spec: MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at(reqMs),
				ResTimestampMock: at(resMs),
			},
		}
	}
	mk := func(name string, kind Kind, op, cid string, idle bool, reqMs, resMs int) WindowedMock {
		return NewWindowedMock(mkMock(name, kind, op, cid, idle, reqMs, resMs))
	}

	ownedNames := func(got WindowMappings) map[string][]string {
		owned := map[string][]string{}
		for _, tc := range got.Tests {
			for _, e := range tc.Mocks {
				owned[tc.ID] = append(owned[tc.ID], e.Name)
			}
		}
		return owned
	}
	workerMap := func(got WindowMappings) map[string]MockEntry {
		worker := map[string]MockEntry{}
		for _, e := range got.Worker {
			worker[e.Name] = e
		}
		return worker
	}

	t.Run("boot-proven background consumer routes bookkeeping to optional worker while keeping data fetches and produce owned", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-1", Start: at(1000), End: at(1020)},
			{TestCase: "post-2", Start: at(1030), End: at(1050)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "shared-cid", true, 100, 500),
			mk("fetch-1", KAFKA, "fetch", "shared-cid", false, 980, 1012),
			mk("produce-1", KAFKA, "produce", "shared-cid", false, 1005, 1010),
			mk("commit-1", KAFKA, "commit", "shared-cid", false, 1015, 1018),
			mk("fetch-2", KAFKA, "fetch", "shared-cid", false, 1016, 1042),
			mk("produce-2", KAFKA, "produce", "shared-cid", false, 1035, 1040),
			mk("commit-2", KAFKA, "commit", "shared-cid", false, 1055, 1058),
			mk("http-1", HTTP, "", "", false, 1002, 1004),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["post-1"], []string{"http-1", "produce-1", "fetch-1"}) {
			t.Fatalf("post-1 owned = %v; want [http-1 produce-1 fetch-1]", owned["post-1"])
		}
		if !reflect.DeepEqual(owned["post-2"], []string{"produce-2", "fetch-2"}) {
			t.Fatalf("post-2 owned = %v; want [produce-2 fetch-2]", owned["post-2"])
		}
		worker := workerMap(got)
		for name, wantPlace := range map[string]string{
			"commit-1": "post-1",
			"commit-2": "post-2",
		} {
			e, ok := worker[name]
			if !ok || e.Place != wantPlace || !e.Optional {
				t.Errorf("worker[%s] = %+v (ok=%v); want Place=%q Optional=true", name, e, ok, wantPlace)
			}
		}
		for _, dataName := range []string{"fetch-1", "fetch-2"} {
			if e, inWorker := worker[dataName]; inWorker {
				t.Errorf("data fetch %s unexpectedly placed in worker: %+v", dataName, e)
			}
		}
	})

	t.Run("quiet-gap poll alone proves background consumer bookkeeping without any boot poll", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-1", Start: at(1000), End: at(1100)},
			{TestCase: "post-2", Start: at(2000), End: at(2100)},
		}
		mocks := []WindowedMock{
			// No poll before post-1; only a quiet-gap poll strictly between post-1 and post-2.
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
			mk("fetch-1", KAFKA, "fetch", "consumer-gap-only", false, 1020, 1040),
			mk("commit-1", KAFKA, "commit", "consumer-gap-only", false, 1050, 1055),
			mk("gap-empty", KAFKA, "fetch", "consumer-gap-only", true, 1200, 1700),
			mk("produce-2", KAFKA, "produce", "producer-1", false, 2010, 2015),
			mk("fetch-2", KAFKA, "fetch", "consumer-gap-only", false, 2020, 2040),
			mk("commit-2", KAFKA, "commit", "consumer-gap-only", false, 2050, 2055),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["post-1"], []string{"produce-1", "fetch-1"}) {
			t.Fatalf("post-1 owned = %v; want [produce-1 fetch-1]", owned["post-1"])
		}
		if !reflect.DeepEqual(owned["post-2"], []string{"produce-2", "fetch-2"}) {
			t.Fatalf("post-2 owned = %v; want [produce-2 fetch-2]", owned["post-2"])
		}
		worker := workerMap(got)
		for name, wantPlace := range map[string]string{
			"commit-1": "post-1",
			"commit-2": "post-2",
		} {
			e, ok := worker[name]
			if !ok || e.Place != wantPlace || !e.Optional {
				t.Errorf("worker[%s] = %+v (ok=%v); want Place=%q Optional=true", name, e, ok, wantPlace)
			}
		}
	})

	t.Run("in-flight data fetch sent before first test and answered inside it stays owned and required", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-replies-1", true, 100, 600),
			mk("gap-empty", KAFKA, "fetch", "consumer-replies-1", true, 600, 990),
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
			mk("reply-fetch", KAFKA, "fetch", "consumer-replies-1", false, 990, 1050),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["post-order-1"], []string{"produce-1", "reply-fetch"}) {
			t.Fatalf("post-order-1 owned = %v; want [produce-1 reply-fetch]", owned["post-order-1"])
		}
	})

	t.Run("in-flight data fetch sent in gap before later test and answered inside it stays owned and required", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "get-health-1", Start: at(1000), End: at(1100)},
			{TestCase: "post-order-2", Start: at(2000), End: at(2100)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-replies-1", true, 100, 600),
			mk("gap-empty", KAFKA, "fetch", "consumer-replies-1", true, 1200, 1700),
			mk("produce-2", KAFKA, "produce", "producer-1", false, 2010, 2015),
			mk("reply-fetch-2", KAFKA, "fetch", "consumer-replies-1", false, 1990, 2050),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["post-order-2"], []string{"produce-2", "reply-fetch-2"}) {
			t.Fatalf("post-order-2 owned = %v; want [produce-2 reply-fetch-2]", owned["post-order-2"])
		}
	})

	t.Run("second-test in-window data fetch started before produce stays owned even after earlier in-flight delivery", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
			{TestCase: "post-order-2", Start: at(2000), End: at(2100)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-replies-1", true, 100, 600),
			mk("gap-empty-1", KAFKA, "fetch", "consumer-replies-1", true, 600, 990),
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
			mk("reply-fetch-1", KAFKA, "fetch", "consumer-replies-1", false, 990, 1050),
			mk("gap-empty-2", KAFKA, "fetch", "consumer-replies-1", true, 1500, 2002),
			mk("produce-2", KAFKA, "produce", "producer-1", false, 2010, 2015),
			mk("reply-fetch-2", KAFKA, "fetch", "consumer-replies-1", false, 2005, 2050),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["post-order-1"], []string{"produce-1", "reply-fetch-1"}) {
			t.Fatalf("post-order-1 owned = %v; want [produce-1 reply-fetch-1]", owned["post-order-1"])
		}
		if !reflect.DeepEqual(owned["post-order-2"], []string{"produce-2", "reply-fetch-2"}) {
			t.Fatalf("post-order-2 owned = %v; want [produce-2 reply-fetch-2]", owned["post-order-2"])
		}
	})

	t.Run("cross-test data fetch sent in first test and answered in second test stays owned by second test", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "t1", Start: at(1000), End: at(1100)},
			{TestCase: "t2", Start: at(1200), End: at(1300)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-g-1", true, 100, 600),
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
			mk("span-fetch", KAFKA, "fetch", "consumer-g-1", false, 1050, 1250),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["t1"], []string{"produce-1"}) {
			t.Fatalf("t1 owned = %v; want [produce-1]", owned["t1"])
		}
		if !reflect.DeepEqual(owned["t2"], []string{"span-fetch"}) {
			t.Fatalf("t2 owned = %v; want [span-fetch]", owned["t2"])
		}
	})

	t.Run("outside-window data deliveries stay required in worker at boot, gap, and post-test", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
			{TestCase: "post-order-2", Start: at(2000), End: at(2100)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-1", true, 100, 300),
			mk("boot-data", KAFKA, "fetch", "consumer-1", false, 350, 400),
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
			mk("gap-data", KAFKA, "fetch", "consumer-1", false, 1050, 1500),
			mk("produce-2", KAFKA, "produce", "producer-1", false, 2010, 2015),
			mk("post-data", KAFKA, "fetch", "consumer-1", false, 2050, 2500),
		}
		got := DeriveWindowMappings(windows, mocks)
		worker := workerMap(got)
		for name, wantPlace := range map[string]string{
			"boot-data": "",
			"gap-data":  "post-order-1",
			"post-data": "post-order-2",
		} {
			e, ok := worker[name]
			if !ok || e.Optional || e.Place != wantPlace {
				t.Errorf("worker[%s] = %+v (ok=%v); want Place=%q Optional=false (required data delivery)", name, e, ok, wantPlace)
			}
		}
	})

	t.Run("synchronous consumer with no outside polls keeps both data fetch and bookkeeping owned", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "get-poll", Start: at(1000), End: at(1500)},
		}
		mocks := []WindowedMock{
			mk("empty-in-win", KAFKA, "fetch", "orders-app", true, 1001, 1480),
			mk("records-in-win", KAFKA, "fetch", "orders-app", false, 1481, 1485),
			mk("commit-in-win", KAFKA, "commit", "orders-app", false, 1486, 1490),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := ownedNames(got)
		if !reflect.DeepEqual(owned["get-poll"], []string{"records-in-win", "commit-in-win"}) {
			t.Fatalf("get-poll owned = %v; want [records-in-win commit-in-win]", owned["get-poll"])
		}
	})

	t.Run("ProvenBackgroundConsumerClients distinguishes proven background consumers from synchronous consumers and producers", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "t1", Start: at(1000), End: at(1100)},
			{TestCase: "t2", Start: at(2000), End: at(2100)},
		}
		bootPoll := mkMock("boot-empty", KAFKA, "fetch", "bg-boot", true, 100, 400)
		bootCommit := mkMock("boot-commit", KAFKA, "commit", "bg-boot", false, 1020, 1030)
		bootProduce := mkMock("boot-produce", KAFKA, "produce", "bg-boot", false, 1010, 1015)
		gapPoll := mkMock("gap-empty", KAFKA, "fetch", "bg-gap", true, 1300, 1700)
		gapFetch := mkMock("gap-fetch", KAFKA, "fetch", "bg-gap", false, 2020, 2040)
		syncFetch := mkMock("sync-fetch", KAFKA, "fetch", "sync-only", false, 1020, 1040)
		syncCommit := mkMock("sync-commit", KAFKA, "commit", "sync-only", false, 1050, 1060)

		all := []*Mock{bootPoll, bootCommit, bootProduce, gapPoll, gapFetch, syncFetch, syncCommit}
		var wm []WindowedMock
		for _, m := range all {
			wm = append(wm, NewWindowedMock(m))
		}
		isBg := ProvenBackgroundConsumerClients(windows, wm)
		if !isBg(bootPoll) || !isBg(bootCommit) {
			t.Errorf("boot-proven consumer poll/bookkeeping should be true: poll=%v commit=%v", isBg(bootPoll), isBg(bootCommit))
		}
		if isBg(bootProduce) {
			t.Errorf("producer publish must never match ProvenBackgroundConsumerClients")
		}
		if !isBg(gapPoll) || !isBg(gapFetch) {
			t.Errorf("quiet-gap-proven consumer poll/fetch should be true: poll=%v fetch=%v", isBg(gapPoll), isBg(gapFetch))
		}
		if isBg(syncFetch) || isBg(syncCommit) {
			t.Errorf("unproven synchronous consumer must be false: fetch=%v commit=%v", isBg(syncFetch), isBg(syncCommit))
		}
		if isBg(nil) {
			t.Errorf("nil mock must be false")
		}
	})
}
