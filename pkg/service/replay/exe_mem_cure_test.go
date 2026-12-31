package replay

import (
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestExactPlanCompactNoEagerOwnedSetAndZeroAllocStaged(t *testing.T) {
	const (
		numTests     = 20
		mocksPerTest = 50
		workerCount  = 1500
		sharedName   = "shared-multi-owner-mock"
	)
	mappings := make(map[string][]models.MockEntry, numTests)
	stored := make([]*models.Mock, 0, numTests*mocksPerTest+workerCount+1)
	stored = append(stored, &models.Mock{Name: sharedName, Kind: models.HTTP})
	for ti := 0; ti < numTests; ti++ {
		testID := fmt.Sprintf("test-%d", ti)
		entries := make([]models.MockEntry, 0, mocksPerTest+1)
		for mi := 0; mi < mocksPerTest; mi++ {
			name := fmt.Sprintf("t%d-m%d", ti, mi)
			entries = append(entries, models.MockEntry{Name: name, Kind: string(models.HTTP)})
			stored = append(stored, &models.Mock{Name: name, Kind: models.HTTP})
		}
		if ti == 0 || ti == 1 {
			// Guard #3: a mock can appear in >1 test's owned list.
			entries = append(entries, models.MockEntry{Name: sharedName, Kind: string(models.HTTP)})
		}
		mappings[testID] = entries
	}
	worker := make([]models.MockEntry, 0, workerCount)
	for wi := 0; wi < workerCount; wi++ {
		name := fmt.Sprintf("worker-%d", wi)
		worker = append(worker, models.MockEntry{Name: name, Kind: string(models.HTTP)})
		stored = append(stored, &models.Mock{Name: name, Kind: models.HTTP})
	}

	plan := newExactPlanWithExcluded(mappings, worker, nil, stored)

	if plan.ownedSet != nil {
		t.Fatalf("newExactPlanWithExcluded eagerly allocated ownedSet (%d tests); want nil until lazily needed", len(plan.ownedSet))
	}

	// Verify exact ownership + multi-owner parity (Guard #3).
	if !plan.isOwnedByTest("test-0", sharedName) || !plan.isOwnedByTest("test-1", sharedName) {
		t.Fatalf("multi-owner mock %q must be owned by both test-0 and test-1", sharedName)
	}
	if plan.isOwnedByTest("test-2", sharedName) {
		t.Fatalf("multi-owner mock %q must not be owned by test-2", sharedName)
	}
	if plan.isOwnedExclusivelyByOtherTest("test-0", sharedName) {
		t.Fatalf("multi-owner mock %q must NOT be exclusively owned by another test relative to test-0", sharedName)
	}
	if !plan.isOwnedExclusivelyByOtherTest("test-2", sharedName) {
		t.Fatalf("multi-owner mock %q MUST be owned by another test relative to test-2", sharedName)
	}
	if !plan.isOwnedExclusivelyByOtherTest("test-0", "t1-m0") {
		t.Fatalf("t1-m0 MUST be exclusively owned by another test relative to test-0")
	}

	// Verify staged() returns all 1500 worker mocks with zero allocations when unheld is empty.
	if got := len(plan.staged()); got != workerCount {
		t.Fatalf("len(plan.staged()) = %d, want %d", got, workerCount)
	}
	allocs := testing.AllocsPerRun(20, func() {
		s := plan.staged()
		if len(s) != workerCount {
			t.Fatalf("unexpected staged len %d", len(s))
		}
	})
	if allocs > 0 {
		t.Fatalf("plan.staged() allocated %.1f allocs/call with 0 unheld mocks; want 0", allocs)
	}
}

func TestExactPlanLazyVsEagerOwnershipRandomParity(t *testing.T) {
	rng := rand.New(rand.NewSource(45472026))
	for trial := 0; trial < 12; trial++ {
		numTests := 1 + rng.Intn(45)
		numShared := rng.Intn(15)
		numWorker := rng.Intn(120)

		mappings := make(map[string][]models.MockEntry, numTests)
		eagerOwned := make(map[string]map[string]bool, numTests)
		allOwners := make(map[string]map[string]bool)
		var stored []*models.Mock
		var allNames []string
		seenStored := make(map[string]bool)
		addStored := func(name string, held bool) {
			if seenStored[name] {
				return
			}
			seenStored[name] = true
			allNames = append(allNames, name)
			if held {
				stored = append(stored, &models.Mock{Name: name, Kind: models.HTTP})
			}
		}

		// Create tests spanning both <= 32 (slice scan) and > 32 (lazy map) regimes.
		testIDs := make([]string, numTests)
		for ti := 0; ti < numTests; ti++ {
			tid := fmt.Sprintf("t%d-%d", trial, ti)
			testIDs[ti] = tid
			eagerOwned[tid] = make(map[string]bool)
			count := rng.Intn(65)
			entries := make([]models.MockEntry, 0, count+numShared)
			for mi := 0; mi < count; mi++ {
				mName := fmt.Sprintf("tr%d-t%d-m%d", trial, ti, mi)
				entries = append(entries, models.MockEntry{Name: mName, Kind: string(models.HTTP)})
				eagerOwned[tid][mName] = true
				if allOwners[mName] == nil {
					allOwners[mName] = make(map[string]bool)
				}
				allOwners[mName][tid] = true
				addStored(mName, true)
			}
			mappings[tid] = entries
		}

		// Inject multi-owner mocks shared across 2..4 distinct tests.
		for si := 0; si < numShared && numTests >= 2; si++ {
			mName := fmt.Sprintf("tr%d-shared-%d", trial, si)
			ownersCount := 2 + rng.Intn(min(3, numTests-1))
			perm := rng.Perm(numTests)[:ownersCount]
			addStored(mName, true)
			allOwners[mName] = make(map[string]bool, ownersCount)
			for _, ti := range perm {
				tid := testIDs[ti]
				mappings[tid] = append(mappings[tid], models.MockEntry{Name: mName, Kind: string(models.HTTP)})
				eagerOwned[tid][mName] = true
				allOwners[mName][tid] = true
			}
		}

		// Worker mocks: mix of held and unheld (not in stored).
		worker := make([]models.MockEntry, 0, numWorker)
		eagerWorker := make(map[string]bool, numWorker)
		var eagerStaged []models.MockEntry
		for wi := 0; wi < numWorker; wi++ {
			wName := fmt.Sprintf("tr%d-worker-%d", trial, wi)
			held := rng.Intn(5) != 0
			e := models.MockEntry{Name: wName, Kind: string(models.HTTP)}
			worker = append(worker, e)
			eagerWorker[wName] = true
			addStored(wName, held)
			if held {
				eagerStaged = append(eagerStaged, e)
			}
		}
		allNames = append(allNames, fmt.Sprintf("tr%d-unknown", trial))

		plan := newExactPlanWithExcluded(mappings, worker, nil, stored)

		// Exercise concurrent readers under -race while asserting 100% parity
		// with the eager oracle.
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(gid int) {
				defer wg.Done()
				if got := plan.staged(); !reflect.DeepEqual(got, eagerStaged) {
					if len(got) != 0 || len(eagerStaged) != 0 {
						errCh <- fmt.Errorf("trial %d g%d staged mismatch: len %d vs %d", trial, gid, len(got), len(eagerStaged))
						return
					}
				}
				for _, mName := range allNames {
					if got, want := plan.isWorker(mName), eagerWorker[mName]; got != want {
						errCh <- fmt.Errorf("trial %d g%d isWorker(%q)=%v want %v", trial, gid, mName, got, want)
						return
					}
				}
				for _, tid := range testIDs {
					for _, mName := range allNames {
						wantOwned := eagerOwned[tid][mName]
						if got := plan.isOwnedByTest(tid, mName); got != wantOwned {
							errCh <- fmt.Errorf("trial %d g%d isOwnedByTest(%q,%q)=%v want %v", trial, gid, tid, mName, got, wantOwned)
							return
						}
						wantExclOther := !wantOwned && len(allOwners[mName]) > 0
						if got := plan.isOwnedExclusivelyByOtherTest(tid, mName); got != wantExclOther {
							errCh <- fmt.Errorf("trial %d g%d isOwnedExclusivelyByOtherTest(%q,%q)=%v want %v", trial, gid, tid, mName, got, wantExclOther)
							return
						}
					}
				}
			}(g)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	}
}
