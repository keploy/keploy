package manager

import (
	"sync"
	"time"
)

// HoldExchanges notes that a parser holds exchanges it made, requested from
// at on, instead of handing them on, until it can tell what they are (the
// Generic recorder's first exchange of a connection that may lie wholly
// inside one test, or an exchange whose answer may go on). stopping is closed
// once the stop of the recording it is made in begins (it asks what is
// pending, BacklogBefore): the parser decides them then, with what it has,
// and hands them on. Until it calls handedOn, after handing them on, they are
// pending for the stop: its streams do not end without them. Nil-safe.
func (m *SyncMockManager) HoldExchanges(at time.Time) (stopping <-chan struct{}, handedOn func()) {
	if m == nil {
		return nil, func() {}
	}
	m.holdsMu.Lock()
	if m.holdsStopping == nil {
		m.holdsStopping = make(chan struct{})
	}
	if m.exchangeHolds == nil {
		m.exchangeHolds = make(map[uint64]int64)
	}
	m.exchangeHoldsNext++
	id := m.exchangeHoldsNext
	m.exchangeHolds[id] = at.UnixNano()
	ch := m.holdsStopping
	m.holdsMu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			m.holdsMu.Lock()
			delete(m.exchangeHolds, id)
			m.holdsMu.Unlock()
		})
	}
}

// stopHolds tells every parser holding exchanges (HoldExchanges) that the
// recording's stop has begun, once.
func (m *SyncMockManager) stopHolds() {
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	if m.holdsStopped {
		return
	}
	m.holdsStopped = true
	if m.holdsStopping == nil {
		m.holdsStopping = make(chan struct{})
	}
	close(m.holdsStopping)
}

// newHoldsSession starts the hold signal of a new recording (SetOutputChannel:
// a re-record): its holds are told of its own stop. Holds made before keep
// the channel they took, closed by the last stop or by none.
func (m *SyncMockManager) newHoldsSession() {
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	if m.holdsStopped {
		m.holdsStopped = false
		m.holdsStopping = make(chan struct{})
	}
	if m.stopSignaled {
		m.stopSignaled = false
		m.stopSignalAt = time.Time{}
		m.stopSignal = make(chan struct{})
	}
}

// RecordingStop returns a channel that is closed when NoteStop records the
// current recording's stop, so parsers blocked waiting for the first byte of
// an answer on a live connection (such as a long-poll or watch in k8s
// auto-record where the application keeps running across the recording's end)
// can wake and emit an OpenAtStop mock while the drain stream is still open.
//
// If NoteStop has already fired for the current recording and reqAt is after
// the stop instant (a call started during shutdown), RecordingStop returns nil
// so the caller waits for its real answer or stream EOF instead of waking
// prematurely. Nil-safe.
func (m *SyncMockManager) RecordingStop(reqAt time.Time) <-chan struct{} {
	if m == nil {
		return nil
	}
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	if m.stopSignaled {
		if !reqAt.IsZero() && !m.stopSignalAt.IsZero() && reqAt.After(m.stopSignalAt) {
			return nil
		}
		return m.stopSignal
	}
	if m.stopSignal == nil {
		m.stopSignal = make(chan struct{})
	}
	return m.stopSignal
}

// RecordingStopAt reports the stop instant passed to NoteStop for the current
// recording and whether NoteStop has fired. Parsers woken by RecordingStop use
// this instant to judge open-at-stop by capture time (chunk ReadAt vs stopAt)
// rather than wake time. Nil-safe.
func (m *SyncMockManager) RecordingStopAt() (time.Time, bool) {
	if m == nil {
		return time.Time{}, false
	}
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	return m.stopSignalAt, m.stopSignaled
}

// signalRecordingStop closes stopSignal once for the current recording.
func (m *SyncMockManager) signalRecordingStop(at time.Time) {
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	if m.stopSignaled {
		return
	}
	m.stopSignaled = true
	m.stopSignalAt = at
	if m.stopSignal == nil {
		m.stopSignal = make(chan struct{})
	}
	close(m.stopSignal)
}

// resetRecordingStop arms a fresh stopSignal for a new recording session.
func (m *SyncMockManager) resetRecordingStop() {
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	if m.stopSignaled {
		m.stopSignaled = false
		m.stopSignalAt = time.Time{}
		m.stopSignal = make(chan struct{})
	}
}

// HoldsSession is the signal the holds of the current recording are told its
// stop by (HoldExchanges' stopping), nil before the first hold or stop
// (stopHolds makes it too): a new one once a re-record follows a stop
// (newHoldsSession). A parser that decided a hold as a stop began compares it
// with the signal that told it, to know whether it is still in that
// recording. Nil-safe.
func (m *SyncMockManager) HoldsSession() <-chan struct{} {
	if m == nil {
		return nil
	}
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	return m.holdsStopping
}

// holdsPendingBefore says why exchanges requested at or before `before` are
// still to be handed on, "" when none are: a parser holds them
// (HoldExchanges).
func (m *SyncMockManager) holdsPendingBefore(before time.Time) string {
	m.holdsMu.Lock()
	defer m.holdsMu.Unlock()
	n := before.UnixNano()
	for _, at := range m.exchangeHolds {
		if at <= n {
			return "a parser holds exchanges from before it until it has decided them (whether a connection's first exchange is one test's, or whether an answer has ended)"
		}
	}
	return ""
}
