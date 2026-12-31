package models

import (
	"sync"
	"sync/atomic"
)

// ConsumerLoopRole classifies a recorded per-test mock's role in an
// asynchronous message-broker consumer/producer pair (such as Kafka Fetch /
// OffsetCommit / OffsetFetch vs Produce).
//
// When a recording proves a consumer client polls autonomously strictly
// outside test windows (before the first test, in a quiet gap between tests,
// or after the last test), that consumer's timer-driven offset bookkeeping
// (ConsumerLoopBookkeeping) belongs to the set's worker scope (optional,
// anchored at its arrival place) rather than to whichever HTTP/gRPC test
// window happened to overlap on the clock. Non-idle data polls stay placed
// where their answer arrived and required there, and producer publishes
// (ConsumerLoopProduce) always remain owned by the test that made them.
type ConsumerLoopRole uint8

const (
	// ConsumerLoopNone marks a mock that is not part of a registered
	// asynchronous consumer loop.
	ConsumerLoopNone ConsumerLoopRole = iota
	// ConsumerLoopPoll is a consumer poll/delivery exchange (for example a
	// Kafka Fetch) whose meaningful arrival moment for non-idle deliveries is
	// its recorded answer timestamp.
	ConsumerLoopPoll
	// ConsumerLoopBookkeeping is asynchronous consumer state bookkeeping (for
	// example Kafka OffsetCommit or OffsetFetch) driven on the consumer loop.
	ConsumerLoopBookkeeping
	// ConsumerLoopProduce is a producer publish exchange (for example Kafka
	// Produce). It always remains owned by the test window that made it.
	ConsumerLoopProduce
)

// ConsumerLoopInfo carries a mock's registered consumer-loop role and its
// client identity (for example Kafka's RequestHeader.ClientID).
type ConsumerLoopInfo struct {
	Role     ConsumerLoopRole
	ClientID string
}

type consumerLoopEntry struct {
	id uint64
	fn func(*Mock) ConsumerLoopInfo
}

type consumerLoopRegistry struct {
	mu     sync.Mutex
	nextID uint64
	byKind atomic.Pointer[map[Kind][]consumerLoopEntry]
}

func (r *consumerLoopRegistry) add(kind Kind, fn func(*Mock) ConsumerLoopInfo) (remove func()) {
	if fn == nil {
		return func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	id := r.nextID
	r.storeLocked(func(next map[Kind][]consumerLoopEntry) {
		next[kind] = append(next[kind], consumerLoopEntry{id: id, fn: fn})
	})
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.storeLocked(func(next map[Kind][]consumerLoopEntry) {
			kept := next[kind][:0]
			for _, e := range next[kind] {
				if e.id != id {
					kept = append(kept, e)
				}
			}
			if len(kept) == 0 {
				delete(next, kind)
				return
			}
			next[kind] = kept
		})
	}
}

func (r *consumerLoopRegistry) storeLocked(edit func(map[Kind][]consumerLoopEntry)) {
	next := make(map[Kind][]consumerLoopEntry)
	if cur := r.byKind.Load(); cur != nil {
		for k, ps := range *cur {
			next[k] = append([]consumerLoopEntry(nil), ps...)
		}
	}
	edit(next)
	r.byKind.Store(&next)
	mockRulesChanged()
}

func (r *consumerLoopRegistry) lookup(m *Mock) ConsumerLoopInfo {
	if m == nil {
		return ConsumerLoopInfo{}
	}
	cur := r.byKind.Load()
	if cur == nil {
		return ConsumerLoopInfo{}
	}
	for _, e := range (*cur)[m.Kind] {
		if info := e.fn(m); info.Role != ConsumerLoopNone {
			return info
		}
	}
	return ConsumerLoopInfo{}
}

var consumerLoopHooks consumerLoopRegistry

// RegisterConsumerLoop declares, for mocks of kind, how to identify
// asynchronous consumer-loop calls (poll/delivery and bookkeeping) vs producer
// publishes. Predicates for one kind are evaluated in registration order and
// the first non-zero Role wins; a nil fn is ignored.
//
// The returned function removes this registration; production code ignores it,
// tests use it to leave the registry as they found it.
func RegisterConsumerLoop(kind Kind, fn func(*Mock) ConsumerLoopInfo) (unregister func()) {
	return consumerLoopHooks.add(kind, fn)
}

// ConsumerLoopOf returns the registered consumer-loop classification for m.
// A mock whose payload is on disk (LeavePayloadOnDisk) answers with what the
// predicates said of it then.
func ConsumerLoopOf(m *Mock) ConsumerLoopInfo {
	if m != nil && m.onDisk != nil {
		if m.onDisk.consumerLoop != nil {
			return *m.onDisk.consumerLoop
		}
		return ConsumerLoopInfo{}
	}
	return consumerLoopHooks.lookup(m)
}

// IsConsumerLoopCall reports whether m is classified as an asynchronous
// consumer-loop poll or bookkeeping call (never a producer publish).
func IsConsumerLoopCall(m *Mock) bool {
	role := ConsumerLoopOf(m).Role
	return role == ConsumerLoopPoll || role == ConsumerLoopBookkeeping
}
