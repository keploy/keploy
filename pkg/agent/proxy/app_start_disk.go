package proxy

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// RangeRecordedSetByKeys implements integrations.RecordedSetKeyRanger on
// MockManager: visits recordings of kind matching any of keys
// (models.RequestKeys) in the store's own recorded order (DiskMocks.RangeKeys
// recordedFirst order, serving already-resident staged copies directly with
// zero disk decode, followed by any resident-only matching entries not on
// disk), deduplicated by name.
//
// Uses m.exact.recorded.staged installed atomically under swapMu alongside
// m.exact.ofKind.staged so a concurrent SetRecordingSource for a next set
// never pairs with the current set's trees. Returns usedIndex=false when self
// is an embedding wrapper (so its RangeRecordedSet override is never
// bypassed), when kind has no registered RequestKeys extractor, when keys is
// empty, or when no staged key-indexed RecordingSource is installed.
func (m *MockManager) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeRecordedSetByKeys(kind, keys, visit)
}

func (m *MockManager) rangeRecordedSetByKeys(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if m == nil || m.closed.Load() || len(keys) == 0 || !models.HasRequestKeys(kind) || !diskListsKind(kind) {
		return false, nil
	}
	m.swapMu.RLock()
	m.exact.recorded.mu.Lock()
	src := m.exact.recorded.staged
	m.exact.recorded.mu.Unlock()
	var staged []*models.Mock
	if src != nil {
		staged = m.stagedOfKind(kind)
	}
	m.swapMu.RUnlock()
	if src == nil {
		return false, nil
	}

	want := make(map[string]struct{}, len(keys))
	wantKeyless := false
	for _, k := range keys {
		if k == "" {
			continue
		}
		if k == integrations.KeylessRequestKey {
			wantKeyless = true
			continue
		}
		want[k] = struct{}{}
	}
	if len(want) == 0 && !wantKeyless {
		return false, nil
	}

	var stagedMatching []*models.Mock
	var stagedByName map[string]*models.Mock
	for _, mk := range staged {
		if mk == nil || mk.Name == "" {
			continue
		}
		matched := false
		hasNonEmptyKey := false
		for _, k := range models.RequestKeys(mk) {
			if k == "" {
				continue
			}
			hasNonEmptyKey = true
			if _, ok := want[k]; ok {
				matched = true
				break
			}
		}
		if !matched && wantKeyless && !hasNonEmptyKey {
			matched = true
		}
		if !matched {
			continue
		}
		if stagedByName == nil {
			stagedByName = make(map[string]*models.Mock)
		}
		if _, dup := stagedByName[mk.Name]; dup {
			continue
		}
		stagedByName[mk.Name] = mk
		stagedMatching = append(stagedMatching, mk)
	}

	seen := make(map[string]struct{})
	stopped := false
	err := src(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if res := stagedByName[name]; res != nil {
				cur := res
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
		}
		if !visit(name, load) {
			stopped = true
			return false
		}
		return true
	})
	if err != nil {
		return false, err
	}
	if stopped {
		return true, nil
	}
	for _, mk := range stagedMatching {
		if _, dup := seen[mk.Name]; dup {
			continue
		}
		seen[mk.Name] = struct{}{}
		cur := mk
		if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
			return true, nil
		}
	}
	return true, nil
}

// RangeRecordedSetByKeys forwards keyed recorded-set lookup on heldScope while
// h's staging epoch has not moved, failing closed (usedIndex=false) if moved.
func (h *heldScope) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h == nil || h.MockManager == nil || h.moved() {
		return false, nil
	}
	type entry struct {
		name string
		load func() (*models.Mock, error)
	}
	var all []entry
	used, err := h.MockManager.rangeRecordedSetByKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
		if h.moved() {
			return false
		}
		all = append(all, entry{name: name, load: load})
		return true
	})
	if !used || h.moved() {
		return false, err
	}
	for _, e := range all {
		if h.moved() {
			return false, nil
		}
		if !visit(e.name, e.load) {
			break
		}
	}
	return true, nil
}

// RangeRecordedSetByKeys forwards keyed recorded-set lookup on roundScope so
// WithinRound scopes never drop to unkeyed RangeRecordedSet walks.
func (s *roundScope) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	return s.MockManager.rangeRecordedSetByKeys(kind, keys, visit)
}

// RangeRecordedSetByKeys forwards keyed recorded-set lookup on scopedMockDb.
func (s *scopedMockDb) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil {
		return false, nil
	}
	return integrations.RangeRecordedSetByKeys(s.MockMemDb, kind, keys, visit)
}

var (
	_ integrations.RecordedSetKeyRanger = (*MockManager)(nil)
	_ integrations.RecordedSetKeyRanger = (*heldScope)(nil)
	_ integrations.RecordedSetKeyRanger = (*roundScope)(nil)
	_ integrations.RecordedSetKeyRanger = (*scopedMockDb)(nil)
)
