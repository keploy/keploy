package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
)

// stoppingSession is a session whose recording has stopped (RecordingDone
// closed) and whose stop is stamped now (StoppedAt).
func stoppingSession() *supervisor.Session {
	done := make(chan struct{})
	close(done)
	s := &supervisor.Session{RecordingDone: done}
	s.StoppedAt()
	return s
}

// A long-poll the upstream still held when the recording stopped is recorded
// as a call with no answer (a timeout the application did not end), which
// replay holds; a call the stop cut short moments after it was sent, one the
// recording did not stop on, and one an end before the stop judged are not.
func TestPendingAtStopFault(t *testing.T) {
	longAgo := func() time.Time { return time.Now().Add(-5 * time.Minute) }

	for _, tc := range []struct {
		name    string
		session func() *supervisor.Session
		reqTs   func() time.Time
		want    bool
	}{
		{
			name:    "a watch waiting at the stop, nothing ended the connection",
			session: stoppingSession,
			reqTs:   longAgo,
			want:    true,
		},
		{
			name: "a watch waiting at the stop, the client's end read after the stop began",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
				return s
			},
			reqTs: longAgo,
			want:  true,
		},
		{
			name: "a watch waiting at the stop, the upstream's end read after the stop began",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)
				return s
			},
			reqTs: longAgo,
			want:  true,
		},
		{
			name:    "an ordinary call sent just before the stop",
			session: stoppingSession,
			reqTs:   func() time.Time { return time.Now().Add(-2 * time.Second) },
		},
		{
			name:    "the recording is not stopping",
			session: func() *supervisor.Session { return &supervisor.Session{RecordingDone: make(chan struct{})} },
			reqTs:   longAgo,
		},
		{
			name:    "no request stamp",
			session: stoppingSession,
			reqTs:   func() time.Time { return time.Time{} },
		},
		{
			name: "the upstream reset the connection before the stop",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkPeerEndedBy(fakeconn.FromDest, true, supervisor.EndMayBeFault)
				return s
			},
			reqTs: longAgo,
		},
		{
			name: "the application gave up before the stop",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
				return s
			},
			reqTs: longAgo,
		},
		{
			name: "the upstream's stream ended at a capture hole",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkEndedAtHole(fakeconn.FromDest, "test hole")
				return s
			},
			reqTs: longAgo,
		},
		{
			name: "the stop closed the client and the upstream wrote after its close",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
				s.MarkEndedWhereClientStopped()
				return s
			},
			reqTs: longAgo,
			want:  true,
		},
		{
			name: "the relay says the client stopped taking the stream",
			session: func() *supervisor.Session {
				s := stoppingSession()
				s.MarkEndedWhereClientStopped()
				return s
			},
			reqTs: longAgo,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pendingAtStopFault(tc.session(), tc.reqTs(), false)
			if !tc.want {
				if f != nil {
					t.Fatalf("recorded fault %+v, want none", f)
				}
				return
			}
			if f == nil {
				t.Fatal("recorded no fault, want a timeout")
			}
			if f.Kind != models.FaultTimeout || f.AppEndedFirst || f.AfterHead {
				t.Fatalf("recorded fault %+v, want a timeout with no head that the application did not end", f)
			}
			if err := f.Validate(); err != nil {
				t.Fatalf("recorded fault does not validate: %v", err)
			}
		})
	}
}
