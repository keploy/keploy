package agent

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type workerRecorderProxy struct {
	*proxy.MockManager
	fullCalls  int
	deltaCalls int
}

func (w *workerRecorderProxy) ServeExactPool(key string, names []string) error {
	w.MockManager.ServeExactPool(key, names)
	return nil
}

func (w *workerRecorderProxy) ServeExactTest(test string, owned []*models.Mock) error {
	w.MockManager.ServeExactTest(test, owned)
	return nil
}

func (w *workerRecorderProxy) ServeExactWorker(names []string) error {
	w.fullCalls++
	w.MockManager.ServeExactWorker(names)
	return nil
}

func (w *workerRecorderProxy) ServeExactWorkerReusable(names, reusable []string) error {
	w.fullCalls++
	w.MockManager.ServeExactWorkerReusable(names, reusable)
	return nil
}

func (w *workerRecorderProxy) ServeExactWorkerReusableRules(names, curatedReusable, ruleReusable []string) error {
	w.fullCalls++
	w.MockManager.ServeExactWorkerReusableRules(names, curatedReusable, ruleReusable)
	return nil
}

func (w *workerRecorderProxy) AddExactWorker(names, curatedReusable, ruleReusable []string) error {
	w.deltaCalls++
	w.MockManager.AddExactWorker(names, curatedReusable, ruleReusable)
	return nil
}

func (w *workerRecorderProxy) ExactServing() bool { return w.MockManager.ExactServing() }

func expectedWorkerLists(worker []models.MockEntry, reached map[string]bool, reachAt map[string]int, bg *testBackground, once map[string]bool) (names, reusable, ruleReusable []string) {
	names = reachableWorker(worker, reached, reachAt, bg, once)
	if len(names) == 0 {
		return nil, nil, nil
	}
	curated := make(map[string]bool)
	rules := make(map[string]bool)
	for _, e := range worker {
		if e.Name == "" {
			continue
		}
		if models.IsWorkerRuleEntry(e) {
			rules[e.Name] = true
		} else if models.IsCuratedBackgroundEntry(e) {
			curated[e.Name] = true
		}
	}
	for _, n := range names {
		if rules[n] {
			ruleReusable = append(ruleReusable, n)
		} else if curated[n] {
			reusable = append(reusable, n)
		}
	}
	return names, reusable, ruleReusable
}

func TestServeWorkerExactly_IncrementalMatchesReachableWorkerWithGiveBackAndRestage(t *testing.T) {
	rng := rand.New(rand.NewSource(20261227))
	mmInc := proxy.NewMockManager(nil, nil, zap.NewNop())
	mmRef := proxy.NewMockManager(nil, nil, zap.NewNop())
	es := &workerRecorderProxy{MockManager: mmInc}

	a := &Agent{}
	makeStaging := func(seed int) ([]models.MockEntry, []string, *testBackground) {
		nTests := 6 + rng.Intn(4)
		order := make([]string, nTests)
		for i := range order {
			order[i] = fmt.Sprintf("T%d", i)
		}
		var entries []models.MockEntry
		bg := &testBackground{
			noSibling: map[string]bool{},
			idle:      map[string]bool{},
		}
		// Start entries (Place == "")
		for j := 0; j < 2+rng.Intn(3); j++ {
			name := fmt.Sprintf("s%d-start-%d", seed, j)
			e := models.MockEntry{Name: name}
			if rng.Intn(5) == 0 {
				e.Rule = models.CuratedBackgroundRule
			}
			entries = append(entries, e)
		}
		for _, testID := range order {
			count := 1 + rng.Intn(4)
			for j := 0; j < count; j++ {
				name := fmt.Sprintf("s%d-%s-%d", seed, testID, j)
				e := models.MockEntry{Name: name, Place: testID}
				switch rng.Intn(6) {
				case 0:
					e.Rule = models.CuratedBackgroundRule
				case 1:
					e.Rule = "worker-rule-1"
				}
				if rng.Intn(4) == 0 {
					bg.noSibling[name] = true
				}
				if rng.Intn(3) == 0 {
					bg.idle[name] = true
				}
				entries = append(entries, e)
			}
		}
		if rng.Intn(2) == 0 {
			bg = nil
		}
		return entries, order, bg
	}

	var curOrder []string
	var curEntries []models.MockEntry

	assertEqual := func(step int, what string) {
		t.Helper()
		a.provenMu.Lock()
		once := onceMembers(a.proven.series, a.proven.once)
		a.provenMu.Unlock()
		a.scopeMu.Lock()
		wantNames, wantReus, wantRules := expectedWorkerLists(curEntries, a.testReached, a.testReachAt, a.testBg, once)
		a.scopeMu.Unlock()

		mmRef.ServeExactWorkerReusableRules(wantNames, wantReus, wantRules)
		gotNames, gotReus, gotRules := mmInc.ExactWorkerSnapshot()
		refNames, refReus, refRules := mmRef.ExactWorkerSnapshot()
		if !slices.Equal(gotNames, refNames) {
			t.Fatalf("step %d (%s): worker names mismatch:\ngot  %v\nwant %v", step, what, gotNames, refNames)
		}
		if !slices.Equal(gotReus, refReus) {
			t.Fatalf("step %d (%s): reusable mismatch:\ngot  %v\nwant %v", step, what, gotReus, refReus)
		}
		if !slices.Equal(gotRules, refRules) {
			t.Fatalf("step %d (%s): ruleReusable mismatch:\ngot  %v\nwant %v", step, what, gotRules, refRules)
		}
	}

	restage := func(seed int, empty bool) {
		a.scopeMu.Lock()
		if empty {
			a.testWorker, a.testBg = nil, nil
			a.forgetReached()
			curOrder, curEntries = nil, nil
		} else {
			entries, order, bg := makeStaging(seed)
			a.testWorker = compactTestWorkerScope(entries)
			a.testBg = bg
			a.forgetReached()
			a.testOrder = order
			a.testOrderAt = make(map[string]int, len(order))
			for i := len(order) - 1; i >= 0; i-- {
				a.testOrderAt[order[i]] = i
			}
			curOrder, curEntries = order, entries
		}
		a.scopeMu.Unlock()
		if err := a.serveWorkerExactly(es); err != nil {
			t.Fatalf("restage serveWorkerExactly: %v", err)
		}
	}

	restage(0, false)
	assertEqual(0, "initial-stage")

	for step := 1; step <= 240; step++ {
		what := ""
		switch rng.Intn(12) {
		case 0:
			what = "restage-new"
			restage(step, false)
		case 1:
			what = "restage-empty"
			restage(step, true)
		case 2:
			what = "toggle-once"
			a.provenMu.Lock()
			if len(a.proven.once) > 0 || len(curEntries) == 0 {
				a.proven.series = nil
				a.proven.once = nil
			} else {
				pick := curEntries[rng.Intn(len(curEntries))].Name
				a.proven.series = map[string][]string{"once-1": {pick}}
				a.proven.once = []string{"once-1"}
			}
			a.provenMu.Unlock()
			if err := a.serveWorkerExactly(es); err != nil {
				t.Fatalf("step %d (%s): %v", step, what, err)
			}
		case 3:
			what = "give-back-and-reopen"
			if len(curOrder) > 0 {
				mmInc.RestartExactKey("k", nil)
				mmRef.RestartExactKey("k", nil)
				tid := curOrder[rng.Intn(len(curOrder))]
				a.scopeMu.Lock()
				a.reachTest(tid)
				a.scopeMu.Unlock()
			}
			if err := a.serveWorkerExactly(es); err != nil {
				t.Fatalf("step %d (%s): %v", step, what, err)
			}
		case 4:
			what = "pass-tests"
			if len(curOrder) > 0 {
				a.scopeMu.Lock()
				a.passTests(rng.Intn(len(curOrder) + 1))
				a.scopeMu.Unlock()
			}
			if err := a.serveWorkerExactly(es); err != nil {
				t.Fatalf("step %d (%s): %v", step, what, err)
			}
		case 5:
			what = "repeat-between-tests-noop"
			if err := a.serveWorkerExactly(es); err != nil {
				t.Fatalf("step %d (%s): %v", step, what, err)
			}
		default:
			if len(curOrder) == 0 {
				what = "restage-after-empty"
				restage(step, false)
			} else {
				tid := curOrder[rng.Intn(len(curOrder))]
				what = "reach-" + tid
				a.scopeMu.Lock()
				a.reachTest(tid)
				a.scopeMu.Unlock()
				if err := a.serveWorkerExactly(es); err != nil {
					t.Fatalf("step %d (%s): %v", step, what, err)
				}
			}
		}
		assertEqual(step, what)
	}
	if es.deltaCalls == 0 {
		t.Fatalf("expected incremental AddExactWorker calls, got 0 (fullCalls=%d)", es.fullCalls)
	}
	t.Logf("verified 240 randomized steps: fullCalls=%d deltaCalls=%d", es.fullCalls, es.deltaCalls)
}

func TestServeWorkerExactly_IncrementalAllocAt12000(t *testing.T) {
	const pauses, perPause = 10, 1200
	order := make([]string, pauses)
	entries := make([]models.MockEntry, 0, pauses*perPause)
	for p := 0; p < pauses; p++ {
		tid := fmt.Sprintf("T%02d", p)
		order[p] = tid
		for j := 0; j < perPause; j++ {
			entries = append(entries, models.MockEntry{
				Name:  fmt.Sprintf("w-p%02d-%04d", p, j),
				Place: tid,
			})
		}
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	es := &workerRecorderProxy{MockManager: mm}
	a := &Agent{}
	a.scopeMu.Lock()
	a.testWorker = compactTestWorkerScope(entries)
	a.testOrder = order
	a.testOrderAt = make(map[string]int, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		a.testOrderAt[order[i]] = i
	}
	a.scopeMu.Unlock()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	if err := a.serveWorkerExactly(es); err != nil {
		t.Fatalf("initial serveWorkerExactly: %v", err)
	}
	for p := 0; p < pauses; p++ {
		a.scopeMu.Lock()
		a.reachTest(order[p])
		a.scopeMu.Unlock()
		if err := a.serveWorkerExactly(es); err != nil {
			t.Fatalf("test %d serveWorkerExactly: %v", p, err)
		}
		// Simulate between-tests pool call with no newly reached test.
		if err := a.serveWorkerExactly(es); err != nil {
			t.Fatalf("between %d serveWorkerExactly: %v", p, err)
		}
	}

	runtime.ReadMemStats(&after)
	allocMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
	gotNames, _, _ := mm.ExactWorkerSnapshot()
	if len(gotNames) != pauses*perPause {
		t.Fatalf("got %d worker names; want %d", len(gotNames), pauses*perPause)
	}
	if es.fullCalls != 1 || es.deltaCalls != pauses {
		t.Fatalf("expected 1 full call and %d delta calls; got full=%d delta=%d", pauses, es.fullCalls, es.deltaCalls)
	}
	t.Logf("12,000 workers x %d tests: TotalAlloc=%.2f MB fullCalls=%d deltaCalls=%d",
		pauses, allocMB, es.fullCalls, es.deltaCalls)
	if allocMB > 8.0 {
		t.Fatalf("incremental worker list allocated %.2f MB (> 8 MB bar)", allocMB)
	}
}

func TestServeWorkerExactly_ConcurrentSendsSerialized(t *testing.T) {
	const pauses = 16
	order := make([]string, pauses)
	entries := make([]models.MockEntry, 0, pauses*10)
	for p := 0; p < pauses; p++ {
		tid := fmt.Sprintf("T%02d", p)
		order[p] = tid
		for j := 0; j < 10; j++ {
			entries = append(entries, models.MockEntry{
				Name:  fmt.Sprintf("cw-p%02d-%02d", p, j),
				Place: tid,
			})
		}
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	es := &workerRecorderProxy{MockManager: mm}
	a := &Agent{}
	a.scopeMu.Lock()
	a.testWorker = compactTestWorkerScope(entries)
	a.testOrder = order
	a.testOrderAt = make(map[string]int, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		a.testOrderAt[order[i]] = i
	}
	a.scopeMu.Unlock()

	if err := a.serveWorkerExactly(es); err != nil {
		t.Fatalf("initial serveWorkerExactly: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for p := id; p < pauses; p += 4 {
				a.scopeMu.Lock()
				a.reachTest(order[p])
				a.scopeMu.Unlock()
				if err := a.serveWorkerExactly(es); err != nil {
					t.Errorf("concurrent serveWorkerExactly(%s): %v", order[p], err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	gotNames, _, _ := mm.ExactWorkerSnapshot()
	if len(gotNames) != pauses*10 {
		t.Fatalf("concurrent serveWorkerExactly lost workers: got %d, want %d", len(gotNames), pauses*10)
	}
}
