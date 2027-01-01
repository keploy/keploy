package manager

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The queue keeps nothing until a stream reads it, wakes that stream, keeps
// what no stream has taken for the next one, and is bounded.
func TestTellLeftOutQueuesForTheStream(t *testing.T) {
	at := time.Now()
	var none *SyncMockManager
	none.TellLeftOut(at, at.Add(time.Second), models.LeftOutLostMock)
	if none.LeftOutWake() != nil || none.TakeLeftOut() != nil {
		t.Fatal("a nil manager has a queue")
	}
	m := New(zap.NewNop())
	m.TellLeftOut(at, at.Add(time.Second), models.LeftOutLostMock)
	if got := m.TakeLeftOut(); len(got) != 0 {
		t.Fatalf("a manager no stream reads kept %+v", got)
	}
	wake := m.LeftOutWake()
	m.TellLeftOut(at, at.Add(time.Second), models.LeftOutLostMock)
	m.TellLeftOut(time.Time{}, at, models.LeftOutLostMock) // no span
	m.TellLeftOut(at.Add(time.Second), at.Add(2*time.Second), models.LeftOutMemoryPressure)
	select {
	case <-wake:
	default:
		t.Fatal("the stream was not woken")
	}
	if m.LeftOutWake() != wake {
		t.Fatal("a second stream reads another queue")
	}
	got := m.TakeLeftOut()
	if len(got) != 2 || got[0].Reason != models.LeftOutLostMock || got[1].Reason != models.LeftOutMemoryPressure || !got[0].Start.Equal(at) {
		t.Fatalf("got %+v", got)
	}
	for i := 0; i < maxLeftOutPending+10; i++ {
		m.TellLeftOut(at, at.Add(time.Second), models.LeftOutLostMock)
	}
	if n := len(m.TakeLeftOut()); n != maxLeftOutPending {
		t.Fatalf("the queue kept %d, want its bound %d", n, maxLeftOutPending)
	}
}
