package mock

import (
	"context"
	"fmt"
	"sort"
	"sync"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"

	"go.keploy.io/server/v3/pkg/models"
)

// WHO NAMES A TEST'S REPEATED READS.
//
// Exact serving answers a test's repeated read once more than recorded, and
// does not charge one of its recordings left unmade, only when the replay
// names it (models.ScopeTableReq.RepeatReads) and its recordings prove it one
// read with one answer (httpint.RepeatReadOf, under the header noise the
// agent matches the set's calls with). Which reads a replay names is
// the namer's to decide (RegisterRepeatReadNamer): keploy enterprise
// registers one, which also says each read in the test's keploy.lock entry
// and leaves out the endpoints a keploy.yml lists as never repeated. keploy
// alone registers none: it names no read, and serves every test its exact
// count.

// RepeatReadNamer names the repeated reads of each test of mock set set that
// a replay serves under the proven switch. noise is the header noise the
// agent matches the set's calls with (httpint.NewRepeatReadNoise), which a
// read's proof (httpint.RepeatReadOf) excuses and no other. owned is, by
// test ID, the test's own recordings the agent holds, in the order its
// mapping lists them. It returns each test's reads by test ID; a read naming
// a recording owned does not hold for its test is not sent.
type RepeatReadNamer func(set string, noise httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead

var repeatReadNamer struct {
	mu  sync.RWMutex
	reg *RepeatReadNamer
}

// RegisterRepeatReadNamer makes n name each replayed test's repeated reads. One
// registration: a second panics, as does a nil n. The returned function
// removes it (tests); it removes only the registration it returned.
func RegisterRepeatReadNamer(n RepeatReadNamer) (unregister func()) {
	if n == nil {
		panic("mock.RegisterRepeatReadNamer: a nil namer")
	}
	repeatReadNamer.mu.Lock()
	defer repeatReadNamer.mu.Unlock()
	if repeatReadNamer.reg != nil {
		panic("mock.RegisterRepeatReadNamer: a namer is registered already")
	}
	reg := &n
	repeatReadNamer.reg = reg
	return func() {
		repeatReadNamer.mu.Lock()
		defer repeatReadNamer.mu.Unlock()
		if repeatReadNamer.reg == reg {
			repeatReadNamer.reg = nil
		}
	}
}

// namedRepeatReads is the repeated reads the registered namer names for set's
// tests (table: each test's own recordings the agent holds, by name), under
// noise, each keeping only reads of at least two of its test's own recordings;
// nil when no namer is registered or it names none. When mocks have payloads
// on disk (IndexTestSetMocks), HTTP mocks are read back one test at a time and
// dropped before moving to the next test so peak memory stays bounded; any
// read-back error is returned so the caller refuses rather than proceeding
// with missing repeat-read metadata.
func namedRepeatReads(ctx context.Context, set string, noise httpint.RepeatReadNoise, table map[string][]string, loaded []*models.Mock) (map[string][]models.RepeatRead, error) {
	repeatReadNamer.mu.RLock()
	reg := repeatReadNamer.reg
	repeatReadNamer.mu.RUnlock()
	if reg == nil {
		return nil, nil
	}
	byName := make(map[string]*models.Mock, len(loaded))
	for _, mk := range loaded {
		if mk != nil {
			byName[mk.Name] = mk
		}
	}
	owned := make(map[string][]*models.Mock, len(table))
	hasOnDiskHTTP := false
	for test, names := range table {
		httpCount := 0
		testOnDiskHTTP := false
		for _, n := range names {
			if mk, ok := byName[n]; ok {
				owned[test] = append(owned[test], mk)
				if mk.Kind == models.HTTP {
					httpCount++
					if mk.PayloadOnDisk() {
						testOnDiskHTTP = true
					}
				}
			}
		}
		if httpCount >= 2 && testOnDiskHTTP {
			hasOnDiskHTTP = true
		}
	}

	var out map[string][]models.RepeatRead
	collect := func(res map[string][]models.RepeatRead, scope map[string][]*models.Mock) {
		for test, reads := range res {
			own := make(map[string]bool, len(scope[test]))
			for _, mk := range scope[test] {
				own[mk.Name] = true
			}
			for _, r := range reads {
				if r.Name == "" || len(r.Mocks) < 2 || !allOwn(r.Mocks, own) {
					continue
				}
				if out == nil {
					out = map[string][]models.RepeatRead{}
				}
				out[test] = append(out[test], models.RepeatRead{Name: r.Name, Mocks: append([]string(nil), r.Mocks...)})
			}
		}
	}

	if !hasOnDiskHTTP {
		collect((*reg)(set, noise, owned), owned)
		return out, nil
	}

	// Stream one test at a time when HTTP payloads are on disk so hydrated
	// bodies from earlier tests are eligible for GC before later tests load.
	tests := make([]string, 0, len(owned))
	for test := range owned {
		tests = append(tests, test)
	}
	sort.Strings(tests)

	for _, test := range tests {
		mks := owned[test]
		httpCount := 0
		var onDiskIdx []int
		var onDiskHTTP []*models.Mock
		for i, mk := range mks {
			if mk.Kind == models.HTTP {
				httpCount++
				if mk.PayloadOnDisk() {
					onDiskIdx = append(onDiskIdx, i)
					onDiskHTTP = append(onDiskHTTP, mk)
				}
			}
		}
		batch := mks
		if httpCount >= 2 && len(onDiskHTTP) > 0 {
			resolved, _, err := models.WithPayloads(ctx, onDiskHTTP)
			if err != nil {
				return nil, fmt.Errorf("read back HTTP mocks for test %q: %w", test, err)
			}
			if len(resolved) != len(onDiskHTTP) {
				return nil, fmt.Errorf("read back HTTP mocks for test %q: got %d of %d mocks", test, len(resolved), len(onDiskHTTP))
			}
			batch = make([]*models.Mock, len(mks))
			copy(batch, mks)
			for j, idx := range onDiskIdx {
				batch[idx] = resolved[j]
			}
		}
		single := map[string][]*models.Mock{test: batch}
		collect((*reg)(set, noise, single), single)
	}
	return out, nil
}

// allOwn reports whether every name is one own holds.
func allOwn(names []string, own map[string]bool) bool {
	for _, n := range names {
		if !own[n] {
			return false
		}
	}
	return true
}
