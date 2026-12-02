package manager

import (
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A parser's held exchanges are pending for the recording's stop until it has
// handed them on; the stop's first ask tells every holder, and one that holds
// after it is told at once.
func TestHeldExchangesArePendingForTheStopUntilHandedOn(t *testing.T) {
	m := New(zap.NewNop())
	m.SetWatermark(&backlogWatermark{})
	t0 := time.Unix(5000, 0)
	stopping, handedOn := m.HoldExchanges(t0)
	if closed(stopping) {
		t.Fatal("the holder was told to stop before the stop began")
	}
	if st := m.BacklogBefore(t0.Add(-time.Second)); st.Pending {
		t.Fatalf("exchanges held from after the stop's time are pending for it: %+v", st)
	}
	if !closed(stopping) {
		t.Fatal("the stop's ask did not tell the holder")
	}
	st := m.BacklogBefore(t0.Add(time.Second))
	if !st.Known || !st.Pending || !strings.Contains(st.WaitingOn, "holds exchanges") {
		t.Fatalf("held exchanges from before the stop: %+v, want pending, saying so", st)
	}
	handedOn()
	handedOn()
	if st := m.BacklogBefore(t0.Add(time.Second)); st.Pending {
		t.Fatalf("handed on, still pending: %+v", st)
	}
	late, lateHandedOn := m.HoldExchanges(t0)
	if !closed(late) {
		t.Fatal("a hold after the stop began was not told at once")
	}
	lateHandedOn()
	var nilMgr *SyncMockManager
	s, d := nilMgr.HoldExchanges(t0)
	d()
	if s != nil {
		t.Fatal("a nil manager tells of a stop")
	}
}

// A re-record (a new output channel) starts a new hold signal: its holds wait
// for its own stop, while a hold from the recording before keeps the channel
// that one's stop closed.
func TestANewRecordingsHoldsWaitForItsOwnStop(t *testing.T) {
	m := New(zap.NewNop())
	m.SetWatermark(&backlogWatermark{})
	m.SetOutputChannel(make(chan *models.Mock, 1))
	t0 := time.Unix(5000, 0)
	old, oldHandedOn := m.HoldExchanges(t0)
	m.BacklogBefore(t0.Add(time.Second)) // the first recording's stop
	if !closed(old) {
		t.Fatal("the first recording's stop did not tell its hold")
	}
	m.SetOutputChannel(make(chan *models.Mock, 1)) // the next recording
	next, nextHandedOn := m.HoldExchanges(t0.Add(time.Minute))
	if closed(next) {
		t.Fatal("a hold of the next recording is told its stop has begun")
	}
	if !closed(old) {
		t.Fatal("the hold from before lost the stop it was told")
	}
	oldHandedOn()
	m.BacklogBefore(t0.Add(2 * time.Minute)) // the next recording's stop
	if !closed(next) {
		t.Fatal("the next recording's stop did not tell its hold")
	}
	nextHandedOn()
}

// HoldsSession is the stop signal a hold made now takes: none before the
// first hold, the same until a re-record follows a stop, and a new one then.
func TestHoldsSessionIsTheSignalAHoldTakes(t *testing.T) {
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("a nil manager's HoldsSession panicked: %v", r)
			}
		}()
		if (*SyncMockManager)(nil).HoldsSession() != nil {
			t.Fatal("a nil manager has a hold signal")
		}
	}()
	m := New(zap.NewNop())
	m.SetWatermark(&backlogWatermark{})
	m.SetOutputChannel(make(chan *models.Mock, 1))
	if m.HoldsSession() != nil {
		t.Fatal("a hold signal before any hold")
	}
	t0 := time.Unix(5000, 0)
	first, handedOn := m.HoldExchanges(t0)
	if m.HoldsSession() != first {
		t.Fatal("the signal is not the one the hold took")
	}
	m.BacklogBefore(t0.Add(time.Second)) // the stop
	handedOn()
	if m.HoldsSession() != first {
		t.Fatal("the signal changed at the stop, before any re-record")
	}
	m.SetOutputChannel(make(chan *models.Mock, 1)) // the re-record
	next, nextHandedOn := m.HoldExchanges(t0.Add(time.Minute))
	defer nextHandedOn()
	if s := m.HoldsSession(); s == first || s != next {
		t.Fatal("the re-record's signal is not the one its holds take")
	}
}

func TestRecordingStopSignal(t *testing.T) {
	var nilMgr *SyncMockManager
	if nilMgr.RecordingStop(time.Now()) != nil {
		t.Fatal("nil manager returned non-nil RecordingStop channel")
	}

	m := New(zap.NewNop())
	m.SetOutputChannel(make(chan *models.Mock, 1))
	t0 := time.Unix(6000, 0)

	sig := m.RecordingStop(t0)
	if sig == nil || closed(sig) {
		t.Fatal("RecordingStop must return an open channel before NoteStop")
	}

	stopAt := t0.Add(5 * time.Second)
	m.NoteStop(stopAt)
	if !closed(sig) {
		t.Fatal("NoteStop did not close RecordingStop channel")
	}

	// A request started before stopAt sees the closed channel immediately.
	if before := m.RecordingStop(t0.Add(time.Second)); before == nil || !closed(before) {
		t.Fatal("request started before stopAt should see closed RecordingStop")
	}
	// A shutdown-time request started after stopAt gets nil so it waits for
	// its real answer or EOF instead of waking prematurely.
	if after := m.RecordingStop(stopAt.Add(time.Second)); after != nil {
		t.Fatal("request started after stopAt must get nil RecordingStop")
	}

	// Starting a new recording resets the signal to a fresh open channel.
	m.SetOutputChannel(make(chan *models.Mock, 1))
	next := m.RecordingStop(stopAt.Add(10 * time.Second))
	if next == nil || closed(next) {
		t.Fatal("SetOutputChannel did not reset RecordingStop for the next recording")
	}
	if !closed(sig) {
		t.Fatal("previous recording's signal lost its closed state")
	}

	// A stale NoteStop older than endedStopAt must not fire the new session.
	m.EndStoppedRecording()
	m.StartRecordSession()
	fresh := m.RecordingStop(stopAt.Add(20 * time.Second))
	if fresh == nil || closed(fresh) {
		t.Fatal("StartRecordSession did not arm a fresh RecordingStop channel")
	}
	m.NoteStop(stopAt) // older/equal to endedStopAt
	if closed(fresh) {
		t.Fatal("stale NoteStop fired the new recording's stop signal")
	}
	m.NoteStop(stopAt.Add(30 * time.Second))
	if !closed(fresh) {
		t.Fatal("new recording's NoteStop did not close its RecordingStop channel")
	}
}

type hookWatermark struct {
	onPending func(before time.Time) bool
}

func (w hookWatermark) Settled(_, _ string, _, _ time.Time) bool { return true }
func (w hookWatermark) PendingBefore(b time.Time) bool           { return w.onPending(b) }

// TestBacklogBefore_UpstreamToDownstreamHandoversNeverReportClear pins that
// BacklogBefore checks stages in upstream-to-downstream order so work moving
// from one stage into the next during a single BacklogBefore call cannot slip
// past both checks and report Pending: false.
func TestBacklogBefore_UpstreamToDownstreamHandoversNeverReportClear(t *testing.T) {
	t0 := time.Unix(6000, 0)
	stop := t0.Add(10 * time.Second)

	t.Run("watermark_to_hold", func(t *testing.T) {
		m := New(zap.NewNop())
		var release func()
		m.SetWatermark(hookWatermark{onPending: func(time.Time) bool {
			if release == nil {
				_, release = m.HoldExchanges(t0)
			}
			return false
		}})
		defer func() {
			if release != nil {
				release()
			}
		}()
		if st := m.BacklogBefore(stop); !st.Known || !st.Pending {
			t.Fatalf("handover from watermark to hold reported clear: %+v", st)
		}
	})

	t.Run("watermark_to_handon", func(t *testing.T) {
		m := New(zap.NewNop())
		out := make(chan *models.Mock)
		m.SetOutputChannel(out)
		t.Cleanup(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				for range out {
				}
			}()
			m.CloseOutChan()
			<-done
		})
		var emitted bool
		m.SetWatermark(hookWatermark{onPending: func(time.Time) bool {
			if !emitted {
				emitted = true
				mk := &models.Mock{Name: "handon", Spec: models.MockSpec{ReqTimestampMock: t0}}
				if drop := m.AddMock(mk); drop != MockTaken {
					t.Errorf("AddMock = %v, want MockTaken", drop)
				}
			}
			return false
		}})
		if st := m.BacklogBefore(stop); !st.Known || !st.Pending {
			t.Fatalf("handover from watermark to handOn reported clear: %+v", st)
		}
		<-out
		if drained := m.OutDrainedTo(out); drained != nil {
			<-drained
		}
		if st := m.BacklogBefore(stop); st.Pending {
			t.Fatalf("still pending after mock delivered: %+v", st)
		}
	})

	t.Run("incoming_to_held", func(t *testing.T) {
		m := New(zap.NewNop())
		m.SetWatermark(&backlogWatermark{})
		var moved bool
		stopWatch := m.WatchTestCaseQueue(func() int {
			if !moved {
				moved = true
				m.NoteHeld(t0)
			}
			return 0
		})
		defer stopWatch()
		defer m.NoteHeld(time.Time{})
		if st := m.BacklogBefore(stop); !st.Known || !st.Pending {
			t.Fatalf("handover from incoming queue to heldOldest reported clear: %+v", st)
		}
	})

	t.Run("stop_asked_recorded_when_watermark_pending", func(t *testing.T) {
		m := New(zap.NewNop())
		w := &backlogWatermark{}
		w.pending.Store(true)
		m.SetWatermark(w)
		if st := m.BacklogBefore(stop); !st.Pending {
			t.Fatalf("expected pending watermark: %+v", st)
		}
		if got := m.StopAsked(); !got.Equal(stop) {
			t.Fatalf("StopAsked = %v, want %v", got, stop)
		}
	})
}

// TestBacklogBefore_HeldExchangeHandedOnToSyncMockNeverReportsClear reproduces
// the concurrent stop-boundary handover where a parser wakes on HoldExchanges'
// stop channel, hands its mock to SyncMockManager.AddMock (which queues onto
// the async output drainer), and immediately releases its hold while a second
// goroutine polls BacklogBefore before outChan is read.
func TestBacklogBefore_HeldExchangeHandedOnToSyncMockNeverReportsClear(t *testing.T) {
	t0 := time.Unix(6000, 0)
	stop := t0.Add(10 * time.Second)
	for i := 0; i < 200; i++ {
		func() {
			m := New(zap.NewNop())
			m.SetWatermark(&backlogWatermark{})
			out := make(chan *models.Mock)
			m.SetOutputChannel(out)
			defer func() {
				drained := make(chan struct{})
				go func() {
					defer close(drained)
					for range out {
					}
				}()
				m.CloseOutChan()
				<-drained
			}()

			stopping, handedOn := m.HoldExchanges(t0)
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-stopping
				mk := &models.Mock{Name: "held", Spec: models.MockSpec{ReqTimestampMock: t0}}
				if drop := m.AddMock(mk); drop != MockTaken {
					t.Errorf("iter %d: AddMock = %v, want MockTaken", i, drop)
				}
				handedOn()
			}()

			donePolling := make(chan struct{})
			var closePolling sync.Once
			stopPolling := func() { closePolling.Do(func() { close(donePolling) }) }
			var missed bool
			var missedState BacklogState
			var pollWg sync.WaitGroup
			pollWg.Add(1)
			go func() {
				defer pollWg.Done()
				for {
					select {
					case <-donePolling:
						return
					default:
					}
					if st := m.BacklogBefore(stop); !st.Pending {
						missed = true
						missedState = st
						return
					}
				}
			}()
			defer func() {
				stopPolling()
				pollWg.Wait()
				wg.Wait()
			}()

			if st := m.BacklogBefore(stop); !st.Pending {
				t.Fatalf("iter %d: first BacklogBefore reported clear before outChan read: %+v", i, st)
			}
			wg.Wait()
			// Even after handedOn() has returned, out has not been read yet so
			// BacklogBefore must still see the mock in m.sending.
			if st := m.BacklogBefore(stop); !st.Pending {
				t.Fatalf("iter %d: post-handover BacklogBefore reported clear before outChan read: %+v", i, st)
			}
			stopPolling()
			pollWg.Wait()
			if missed {
				t.Fatalf("iter %d: concurrent BacklogBefore slipped between holds and handOn: %+v", i, missedState)
			}

			<-out
			if drained := m.OutDrainedTo(out); drained != nil {
				<-drained
			}
			if st := m.BacklogBefore(stop); st.Pending {
				t.Fatalf("iter %d: still pending after mock drained: %+v", i, st)
			}
		}()
	}
}
