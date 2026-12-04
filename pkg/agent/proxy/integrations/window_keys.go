package integrations

import (
	"strings"
	"sync"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg/models"
)

// WindowGroupKeyFunc extracts the whole-group eviction/admission key for a
// single mock of an evictable kind (DNS, HTTP/1.x, MySQL). Returning ok=false
// pins the mock in memory so it is never evicted from the unfiltered tier.
type WindowGroupKeyFunc func(*models.Mock) (groupKey string, evictable bool)

var windowKeyRegistry struct {
	mu     sync.RWMutex
	byKind map[models.Kind]WindowGroupKeyFunc
}

// RegisterWindowKeyExtractor registers the whole-group key extractor for an
// evictable protocol kind (HTTP/1.x, MySQL). Every other kind stays pinned in
// memory whenever the unfiltered memory window is active.
func RegisterWindowKeyExtractor(kind models.Kind, fn WindowGroupKeyFunc) func() {
	windowKeyRegistry.mu.Lock()
	if windowKeyRegistry.byKind == nil {
		windowKeyRegistry.byKind = make(map[models.Kind]WindowGroupKeyFunc)
	}
	prev := windowKeyRegistry.byKind[kind]
	if fn == nil {
		delete(windowKeyRegistry.byKind, kind)
	} else {
		windowKeyRegistry.byKind[kind] = fn
	}
	windowKeyRegistry.mu.Unlock()
	return func() {
		windowKeyRegistry.mu.Lock()
		if prev == nil {
			delete(windowKeyRegistry.byKind, kind)
		} else {
			windowKeyRegistry.byKind[kind] = prev
		}
		windowKeyRegistry.mu.Unlock()
	}
}

// DNSWindowGroupKey returns the canonical whole-group key for a DNS lookup
// fqdn (matching MockManager.GetStatelessMocks's lowercase FQDN key).
func DNSWindowGroupKey(fqdn string) (string, bool) {
	trimmed := strings.TrimSpace(fqdn)
	if trimmed == "" {
		return "", false
	}
	return "dns\x00" + strings.ToLower(dns.Fqdn(trimmed)), true
}

// WindowGroupKey returns (groupKey, true) iff m belongs to an evictable
// whole-group kind (DNS by fqdn, HTTP/1.x keyed, MySQL keyed) and is safe to
// evict and re-admit whole on miss. Connection-scoped, read-through,
// undelivered, async, and all other protocol kinds return ("", false) and stay
// pinned in memory.
func WindowGroupKey(m *models.Mock) (string, bool) {
	if m == nil || m.Name == "" {
		return "", false
	}
	if m.IsReadThrough() || m.IsUndelivered() || m.IsAsync() {
		return "", false
	}
	if m.Kind == models.DNS {
		if m.Spec.DNSReq == nil {
			return "", false
		}
		return DNSWindowGroupKey(m.Spec.DNSReq.Name)
	}
	if m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return "", false
	}
	if m.Spec.Metadata != nil {
		if m.Spec.Metadata["type"] == "connection" ||
			m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeConnection {
			return "", false
		}
	}
	windowKeyRegistry.mu.RLock()
	fn := windowKeyRegistry.byKind[m.Kind]
	windowKeyRegistry.mu.RUnlock()
	if fn == nil {
		return "", false
	}
	return fn(m)
}

// WindowGroupForLookup maps a RangeSessionMocksWithKey(ix, key) lookup back to
// its whole-group residency key if ix supports on-miss window admission.
func WindowGroupForLookup(ix *MockIndex, key string) (models.Kind, string, bool) {
	if ix == nil || ix.WindowGroup == nil || key == "" {
		return "", "", false
	}
	return ix.WindowGroup(key)
}
