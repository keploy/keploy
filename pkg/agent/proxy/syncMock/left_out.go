package manager

import (
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// maxLeftOutPending bounds the left-out requests waiting for a stream: more
// than a hand-off between two recording owners leaves, at about 80 bytes each.
const maxLeftOutPending = 4096

// leftOutQueue holds the requests left out of the recording until its
// test-case stream tells them (models.LeftOutPart). It outlives a stream: a
// test case a hand-off dropped, or one a broken stream lost, is told on the
// stream that comes next. A span is an absolute time, so one told late to a
// recording it is not of matches none of its calls.
type leftOutQueue struct {
	mu      sync.Mutex
	wake    chan struct{} // nil until a stream reads the queue
	pending []models.LeftOutRequest
}

// TellLeftOut queues, for the recording's test-case stream, the span of a
// request the app served and the recording leaves out, whose calls may have
// been handed on already. It never blocks. It keeps nothing on a manager no
// stream has read yet (LeftOutWake: a DaemonSet's per-app manager, whose
// streams are not keploy's), for a span that cannot be told
// (models.LeftOutSpan), or past maxLeftOutPending. Nil-safe.
func (m *SyncMockManager) TellLeftOut(start, end time.Time, reason string) {
	if m == nil {
		return
	}
	r, ok := models.NewLeftOutRequest(start, end, reason)
	if !ok {
		return
	}
	q := &m.leftOutRequests
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake == nil || len(q.pending) >= maxLeftOutPending {
		return
	}
	q.pending = append(q.pending, r)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// LeftOutWake is signalled when TellLeftOut queues a request, and from the
// first call on the queue keeps them. A recording's test-case stream calls it
// as it opens. Nil-safe.
func (m *SyncMockManager) LeftOutWake() <-chan struct{} {
	if m == nil {
		return nil
	}
	q := &m.leftOutRequests
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
}

// TakeLeftOut takes the queued requests, in the order they were told. Nil-safe.
func (m *SyncMockManager) TakeLeftOut() []models.LeftOutRequest {
	if m == nil {
		return nil
	}
	q := &m.leftOutRequests
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.pending
	q.pending = nil
	return out
}
