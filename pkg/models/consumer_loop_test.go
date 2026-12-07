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

	base := time.Unix(1_800_000_000, 0)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	mk := func(name string, kind Kind, op, cid string, idle bool, reqMs, resMs int) WindowedMock {
		meta := map[string]string{"type": "mocks", "op": op, "cid": cid}
		if idle {
			meta["idle"] = "true"
		}
		m := &Mock{
			Name: name,
			Kind: kind,
			Spec: MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at(reqMs),
				ResTimestampMock: at(resMs),
			},
		}
		return NewWindowedMock(m)
	}

	t.Run("proof1 autonomous boot poll routes consumer fetch and commit to optional worker while keeping produce owned", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-1", Start: at(1000), End: at(1020)},
			{TestCase: "post-2", Start: at(1030), End: at(1050)},
		}
		mocks := []WindowedMock{
			// Same clientId for producer & consumer -- Proof 1 still detects the
			// autonomous consumer loop from boot empty Fetch polls.
			mk("boot-empty", KAFKA, "fetch", "shared-cid", true, 100, 500),
			mk("fetch-1", KAFKA, "fetch", "shared-cid", false, 980, 1012),
			mk("produce-1", KAFKA, "produce", "shared-cid", false, 1005, 1010),
			mk("commit-1", KAFKA, "commit", "shared-cid", false, 1015, 1018),
			mk("fetch-2", KAFKA, "fetch", "shared-cid", false, 1016, 1042),
			mk("produce-2", KAFKA, "produce", "shared-cid", false, 1035, 1040),
			mk("commit-2", KAFKA, "commit", "shared-cid", false, 1055, 1058),
			// Ordinary HTTP call in post-1 stays owned by post-1.
			mk("http-1", HTTP, "", "", false, 1002, 1004),
		}
		got := DeriveWindowMappings(windows, mocks)
		owned := map[string][]string{}
		for _, tc := range got.Tests {
			for _, e := range tc.Mocks {
				owned[tc.ID] = append(owned[tc.ID], e.Name)
			}
		}
		if !reflect.DeepEqual(owned["post-1"], []string{"http-1", "produce-1"}) {
			t.Fatalf("post-1 owned = %v; want [http-1 produce-1]", owned["post-1"])
		}
		if !reflect.DeepEqual(owned["post-2"], []string{"produce-2"}) {
			t.Fatalf("post-2 owned = %v; want [produce-2]", owned["post-2"])
		}
		worker := map[string]MockEntry{}
		for _, e := range got.Worker {
			worker[e.Name] = e
		}
		for name, wantPlace := range map[string]string{
			"fetch-1":  "post-1",
			"commit-1": "post-1",
			"fetch-2":  "post-2",
			"commit-2": "post-2",
		} {
			e, ok := worker[name]
			if !ok || e.Place != wantPlace || !e.Optional {
				t.Errorf("worker[%s] = %+v (ok=%v); want Place=%q Optional=true", name, e, ok, wantPlace)
			}
		}
	})

	t.Run("sync in-window reply fetch stays test-owned even with boot polls or distinct producer", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
		}
		for _, sub := range []struct {
			name  string
			mocks []WindowedMock
		}{
			{
				name: "polled-at-boot",
				mocks: []WindowedMock{
					mk("boot-empty", KAFKA, "fetch", "consumer-replies-1", true, 100, 600),
					mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
					mk("reply-fetch", KAFKA, "fetch", "consumer-replies-1", false, 1016, 1050),
				},
			},
			{
				name: "in-window-only",
				mocks: []WindowedMock{
					mk("produce-1", KAFKA, "produce", "producer-1", false, 1010, 1015),
					mk("reply-fetch", KAFKA, "fetch", "consumer-replies-1", false, 1016, 1050),
				},
			},
		} {
			t.Run(sub.name, func(t *testing.T) {
				got := DeriveWindowMappings(windows, sub.mocks)
				var owned []string
				for _, e := range got.Tests[0].Mocks {
					owned = append(owned, e.Name)
				}
				if !reflect.DeepEqual(owned, []string{"produce-1", "reply-fetch"}) {
					t.Fatalf("post-order-1 owned = %v; want [produce-1 reply-fetch]", owned)
				}
			})
		}
	})

	t.Run("async background poll started inside window before produce routes to optional worker", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-1", Start: at(1000), End: at(1200)},
			{TestCase: "post-2", Start: at(1250), End: at(1270)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-1", true, 100, 600),
			// Poll rolled over during lazy producer startup, strictly before
			// produce-1 fires, and answered right after produce-1 inside post-1.
			mk("bg-fetch-1", KAFKA, "fetch", "consumer-1", false, 1030, 1112),
			mk("produce-1", KAFKA, "produce", "producer-1", false, 1105, 1110),
			// Second delivery spans from gap into post-2, proving async delivery.
			mk("bg-fetch-2", KAFKA, "fetch", "consumer-1", false, 1210, 1262),
			mk("produce-2", KAFKA, "produce", "producer-1", false, 1255, 1260),
		}
		got := DeriveWindowMappings(windows, mocks)
		var owned1, owned2 []string
		for _, e := range got.Tests[0].Mocks {
			owned1 = append(owned1, e.Name)
		}
		for _, e := range got.Tests[1].Mocks {
			owned2 = append(owned2, e.Name)
		}
		if !reflect.DeepEqual(owned1, []string{"produce-1"}) || !reflect.DeepEqual(owned2, []string{"produce-2"}) {
			t.Fatalf("owned = post-1:%v post-2:%v; want [produce-1], [produce-2]", owned1, owned2)
		}
		worker := map[string]MockEntry{}
		for _, e := range got.Worker {
			worker[e.Name] = e
		}
		for name, wantPlace := range map[string]string{"bg-fetch-1": "post-1", "bg-fetch-2": "post-2"} {
			if e, ok := worker[name]; !ok || e.Place != wantPlace || !e.Optional {
				t.Fatalf("worker[%s] = %+v (ok=%v); want Place=%q Optional=true", name, e, ok, wantPlace)
			}
		}
	})

	t.Run("request-synchronized boot consumer keeps in-window fetch even when started slightly before produce", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
			{TestCase: "post-order-2", Start: at(1200), End: at(1300)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "kgo", true, 100, 600),
			mk("boot-data", KAFKA, "fetch", "kgo", false, 610, 620),
			// Both deliveries are completely enclosed in their own test windows
			// (no asynchronous boundary-spanning deliveries), so even if a poll
			// starts slightly before Produce inside the window it stays owned.
			mk("order-1-fetch", KAFKA, "fetch", "kgo", false, 1010, 1050),
			mk("order-1-produce", KAFKA, "produce", "kgo", false, 1012, 1020),
			mk("order-2-fetch", KAFKA, "fetch", "kgo", false, 1210, 1250),
			mk("order-2-produce", KAFKA, "produce", "kgo", false, 1212, 1220),
		}
		got := DeriveWindowMappings(windows, mocks)
		var owned1, owned2 []string
		for _, e := range got.Tests[0].Mocks {
			owned1 = append(owned1, e.Name)
		}
		for _, e := range got.Tests[1].Mocks {
			owned2 = append(owned2, e.Name)
		}
		if !reflect.DeepEqual(owned1, []string{"order-1-fetch", "order-1-produce"}) {
			t.Fatalf("post-order-1 owned = %v; want [order-1-fetch order-1-produce]", owned1)
		}
		if !reflect.DeepEqual(owned2, []string{"order-2-fetch", "order-2-produce"}) {
			t.Fatalf("post-order-2 owned = %v; want [order-2-fetch order-2-produce]", owned2)
		}
	})

	t.Run("boot-time pre-test data delivery stays required in worker", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "post-order-1", Start: at(1000), End: at(1100)},
		}
		mocks := []WindowedMock{
			mk("boot-empty", KAFKA, "fetch", "consumer-1", true, 100, 300),
			mk("boot-data", KAFKA, "fetch", "consumer-1", false, 350, 400),
		}
		got := DeriveWindowMappings(windows, mocks)
		for _, e := range got.Worker {
			if e.Name == "boot-data" {
				if e.Optional || e.Place != "" {
					t.Fatalf("boot-data = %+v; want Place=\"\" Optional=false (required boot delivery)", e)
				}
				return
			}
		}
		t.Fatalf("worker = %+v; missing boot-data", got.Worker)
	})

	t.Run("negative: synchronous consumer inside window with no outside polls stays test-owned", func(t *testing.T) {
		windows := []TestWindow{
			{TestCase: "get-poll", Start: at(1000), End: at(1500)},
		}
		mocks := []WindowedMock{
			mk("empty-in-win", KAFKA, "fetch", "orders-app", true, 1001, 1480),
			mk("records-in-win", KAFKA, "fetch", "orders-app", false, 1481, 1485),
			mk("commit-in-win", KAFKA, "commit", "orders-app", false, 1486, 1490),
		}
		got := DeriveWindowMappings(windows, mocks)
		var owned []string
		for _, e := range got.Tests[0].Mocks {
			owned = append(owned, e.Name)
		}
		if !reflect.DeepEqual(owned, []string{"records-in-win", "commit-in-win"}) {
			t.Fatalf("get-poll owned = %v; want [records-in-win commit-in-win]", owned)
		}
	})
}
