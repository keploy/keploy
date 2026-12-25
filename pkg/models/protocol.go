package models

import (
	"sync"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

var mockProtocolClassifiers struct {
	mu     sync.RWMutex
	byKind map[Kind][]func(*Mock) string
}

// RegisterMockProtocolClassifier registers a classifier for recordings stored
// under kind on disk (for example, SQS recordings stored under Kind HTTP) so
// shared replay and store code resolves their true protocol name before
// consulting provenswitch.ExactMatchingFor. The first classifier returning a
// non-empty string wins.
func RegisterMockProtocolClassifier(kind Kind, fn func(*Mock) string) {
	if kind == "" || fn == nil {
		return
	}
	mockProtocolClassifiers.mu.Lock()
	defer mockProtocolClassifiers.mu.Unlock()
	if mockProtocolClassifiers.byKind == nil {
		mockProtocolClassifiers.byKind = make(map[Kind][]func(*Mock) string)
	}
	mockProtocolClassifiers.byKind[kind] = append(mockProtocolClassifiers.byKind[kind], fn)
}

// MockProtocol returns the canonical provenswitch protocol name for m,
// consulting any classifier registered for m.Kind before falling back to
// provenswitch.CanonicalProtocol(string(m.Kind)).
func MockProtocol(m *Mock) string {
	if m == nil {
		return ""
	}
	if m.onDisk != nil && m.onDisk.protocol != "" {
		return m.onDisk.protocol
	}
	mockProtocolClassifiers.mu.RLock()
	fns := mockProtocolClassifiers.byKind[m.Kind]
	mockProtocolClassifiers.mu.RUnlock()
	for _, fn := range fns {
		if p := fn(m); p != "" {
			if canon := provenswitch.CanonicalProtocol(p); canon != "" {
				return canon
			}
		}
	}
	return provenswitch.CanonicalProtocol(string(m.Kind))
}

// MockExactMatching reports whether strict exact matching is enabled for the
// recording m's protocol in provenswitch.ExactMatchingFor.
func MockExactMatching(m *Mock) bool {
	if m == nil {
		return false
	}
	return provenswitch.ExactMatchingFor(MockProtocol(m))
}
