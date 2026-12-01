package http

import (
	"errors"
	"io"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
)

// endsJudged is what recordV2 decides of a call whose response stream ended
// before the response did, or got no byte of an answer, from the session's
// marks alone: each fault's kind, whether it says the app ended its side first
// (models.Fault.AppEndedFirst, which replay holds past the app's FIN), and
// whether an unanswered call was still open at the recording's end
// (models.Fault.OpenAtStop).
type endsJudged struct {
	leftOut                string // partAnswerLeftOut's reason; "" where it keeps the exchange
	part, noneOf           models.FaultKind
	partFirst, noneOfFirst bool
	noneOfOpenAtStop       bool
}

func judge(s *supervisor.Session) endsJudged {
	var j endsJudged
	if reason, ok := partAnswerLeftOut(s); ok {
		j.leftOut = reason
	}
	if f := partAnswerFault(s); f != nil {
		j.part, j.partFirst = f.Kind, f.AppEndedFirst
	}
	if f := noAnswerFault(s, io.EOF, 1); f != nil {
		j.noneOf, j.noneOfFirst, j.noneOfOpenAtStop = f.Kind, f.AppEndedFirst, f.OpenAtStop
	}
	return j
}

// The client's own end judges a call where the relay says the client stopped
// taking the stream (Session.EndedWhereClientStopped), or that the client's
// end was in before the upstream's reached it (Session.ClientEndedBeforeDest),
// or the client's end came first, whichever end the session marked first and whatever the
// upstream's end was (read before the stop or after it began): an end that
// records no fault leaves a part answer out with its reason; for an unanswered
// call, EndAtStop and EndAtExit record OpenAtStop (the recording ended while
// the call waited for its first answer byte), EndUnjudged records nothing, and
// EndMayBeFault records the app's giving up (timeout, AppEndedFirst). An app's
// end read before the stop began is its own, though the upstream's end, read
// first, came after it.
func TestRecordV2Faults_TheClientsOwnEndJudgesWhicheverEndIsMarkedFirst(t *testing.T) {
	for _, tc := range []struct {
		why  supervisor.NoFaultEnd
		want endsJudged
	}{
		{supervisor.EndAtStop, endsJudged{leftOut: supervisor.LeftOutPartwayAtStop, noneOf: models.FaultTimeout, noneOfOpenAtStop: true}},
		{supervisor.EndAtExit, endsJudged{leftOut: supervisor.LeftOutPartwayAtExit, noneOf: models.FaultTimeout, noneOfOpenAtStop: true}},
		{supervisor.EndUnjudged, endsJudged{leftOut: supervisor.LeftOutPartwayUnjudged}},
		{supervisor.EndMayBeFault, endsJudged{part: models.FaultStoppedReading, noneOf: models.FaultTimeout, partFirst: true, noneOfFirst: true}},
	} {
		for _, dest := range []supervisor.NoFaultEnd{supervisor.EndMayBeFault, supervisor.EndAtStop} {
			for _, clientFirst := range []bool{true, false} {
				for _, word := range []struct{ stopped, before bool }{{true, false}, {false, true}, {true, true}, {false, false}} {
					if !clientFirst && !word.stopped && !word.before {
						continue // the upstream's own end, below
					}
					for _, reset := range []bool{false, true} {
						s := &supervisor.Session{}
						if clientFirst {
							s.MarkPeerEndedBy(fakeconn.FromClient, false, tc.why)
							s.MarkPeerEndedBy(fakeconn.FromDest, reset, dest)
						} else {
							s.MarkPeerEndedBy(fakeconn.FromDest, reset, dest)
							s.MarkPeerEndedBy(fakeconn.FromClient, false, tc.why)
						}
						if word.stopped {
							s.MarkEndedWhereClientStopped()
						}
						if word.before {
							s.MarkClientEndedBeforeDest()
						}
						if got := judge(s); got != tc.want {
							t.Errorf("the client's end %d, the upstream's %d, the client's first: %v, the relay's word: %v, the client's end in before the upstream's reached it: %v, the upstream's reset: %v: judged %+v, want %+v",
								tc.why, dest, clientFirst, word.stopped, word.before, reset, got, tc.want)
						}
					}
				}
			}
		}
	}
}

// Where the client's end does not judge the call, the end the relay read
// does, as before: the upstream's close or reset came first with no word from
// the relay that the client stopped or had ended its side before (its own
// fault, whatever the client's end after it), and a client's end the relay
// never read leaves the call to the upstream's end it did read, the relay's
// word or not.
func TestRecordV2Faults_TheUpstreamsEndJudgesWhereTheClientsDoesNot(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(s *supervisor.Session)
		want endsJudged
	}{
		{"the upstream's close first, then the client's exit", func(s *supervisor.Session) {
			s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndMayBeFault)
			s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtExit)
		}, endsJudged{part: models.FaultTruncate, noneOf: models.FaultEOF}},
		{"the upstream's reset first, then the client's exit", func(s *supervisor.Session) {
			s.MarkPeerEndedBy(fakeconn.FromDest, true, supervisor.EndMayBeFault)
			s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtExit)
		}, endsJudged{part: models.FaultReset, noneOf: models.FaultReset}},
		{"the relay's word, the upstream's close read, the client's end never", func(s *supervisor.Session) {
			s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndMayBeFault)
			s.MarkEndedWhereClientStopped()
		}, endsJudged{part: models.FaultStoppedReading, noneOf: models.FaultEOF, partFirst: true}},
		{"the relay's word, the upstream's close read at the stop, the client's end never", func(s *supervisor.Session) {
			s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)
			s.MarkEndedWhereClientStopped()
		}, endsJudged{noneOf: models.FaultTimeout, noneOfOpenAtStop: true}},
		{"the client's end in before the upstream's reached it, the upstream's close read, the client's end never", func(s *supervisor.Session) {
			s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndMayBeFault)
			s.MarkClientEndedBeforeDest()
		}, endsJudged{part: models.FaultTruncate, noneOf: models.FaultEOF}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &supervisor.Session{}
			tc.mark(s)
			if got := judge(s); got != tc.want {
				t.Errorf("judged %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestNoAnswerFault_OpenAtStopAndGuards pins every branch of noAnswerFault
// (U1-U7): stop/exit/relay-teardown/upstream-after-stop unanswered calls record
// Timeout+OpenAtStop (never AppEndedFirst), while EndUnjudged, ErrClosed,
// EndedAtHole, and ServerSpokeUnasked keep returning nil, and EndMayBeFault
// keeps returning Timeout+AppEndedFirst.
func TestNoAnswerFault_OpenAtStopAndGuards(t *testing.T) {
	openWant := &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
	gaveUpWant := &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true}

	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T) *supervisor.Session
		err       error
		exchanges int
		want      *models.Fault
	}{
		{
			name: "U1: client end judged at stop records OpenAtStop",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      openWant,
		},
		{
			name: "U2: client end judged at exit records OpenAtStop",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtExit)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      openWant,
		},
		{
			name: "U3: client end unjudged records nil",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndUnjudged)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      nil,
		},
		{
			name: "U4: client end may be fault records Timeout with AppEndedFirst only",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      gaveUpWant,
		},
		{
			name: "U5: no peer end and io.EOF without hole records OpenAtStop",
			setup: func(*testing.T) *supervisor.Session {
				return &supervisor.Session{}
			},
			err:       io.EOF,
			exchanges: 1,
			want:      openWant,
		},
		{
			name: "U6a: ErrClosed records nil",
			setup: func(*testing.T) *supervisor.Session {
				return &supervisor.Session{}
			},
			err:       fakeconn.ErrClosed,
			exchanges: 1,
			want:      nil,
		},
		{
			name: "U6b: EndedAtHole records nil",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkEndedAtHole(fakeconn.FromDest, "per_conn_cap")
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      nil,
		},
		{
			name: "U6c: ServerSpokeUnasked records nil",
			setup: func(t *testing.T) *supervisor.Session {
				c := newCapture(t)
				c.resp(1, idleTimeout)
				c.req(2, jdkRequest(7))
				close(c.client)
				close(c.dest)
				if _, err := c.sess.NextRequest(models.HTTP, false); err != nil {
					t.Fatalf("NextRequest: %v", err)
				}
				// Advance the dest stream past the floor set by NextRequest so
				// the unasked run is dropped and ServerSpokeUnasked is marked.
				if _, err := c.sess.DestStream.Peek(); !errors.Is(err, io.EOF) {
					t.Fatalf("DestStream.Peek: got %v, want io.EOF", err)
				}
				if !c.sess.ServerSpokeUnasked() {
					t.Fatal("setup: expected ServerSpokeUnasked to be true")
				}
				return c.sess
			},
			err:       io.EOF,
			exchanges: 1,
			want:      nil,
		},
		{
			name: "U7a: upstream close first after stop records OpenAtStop",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      openWant,
		},
		{
			name: "U7b: upstream reset first after stop records OpenAtStop",
			setup: func(*testing.T) *supervisor.Session {
				s := &supervisor.Session{}
				s.MarkPeerEndedBy(fakeconn.FromDest, true, supervisor.EndAtStop)
				return s
			},
			err:       io.EOF,
			exchanges: 1,
			want:      openWant,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.setup(t)
			got := noAnswerFault(s, tc.err, tc.exchanges)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("noAnswerFault = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("noAnswerFault = nil, want %+v", tc.want)
			}
			if got.Observed == "" {
				t.Errorf("noAnswerFault returned empty Observed")
			}
			if got.Kind != tc.want.Kind || got.OpenAtStop != tc.want.OpenAtStop || got.AppEndedFirst != tc.want.AppEndedFirst || got.AfterHead != tc.want.AfterHead {
				t.Fatalf("noAnswerFault = %+v, want kind=%q open_at_stop=%v app_ended_first=%v after_head=%v",
					got, tc.want.Kind, tc.want.OpenAtStop, tc.want.AppEndedFirst, tc.want.AfterHead)
			}
		})
	}
}
