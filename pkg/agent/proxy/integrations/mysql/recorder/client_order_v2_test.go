package recorder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The rows below are about one question the recorder asks after each response:
// did the client send another command before that response reached the capture?
// If it did, the response may be another command's, as when the capture lost a
// whole response. "No" has to be proven. What cannot say (an empty stream, a
// producer that does not know, a reader closed early) is not a "no".

// steppedRecording is RecordV2 on a connection past recordChunks' handshake,
// for a test that decides when each later chunk reaches the recorder.
type steppedRecording struct {
	*v2Harness
	t       *testing.T
	cancel  context.CancelFunc
	leftOut *orphanSpans
	logs    *observer.ObservedLogs
	stops   atomic.Int64
	// order follows the chunks push puts on, for a session given it (ordered).
	order *testStreamOrder
	// handshake is how many client bytes the handshake took.
	handshake int64
	// cleared is how many client bytes the recorder had consumed when it last
	// said it was done with its input (Session.OnPendingCleared).
	cleared atomic.Int64
	ended   chan struct{}
	err     error // RecordV2's, once ended is closed
}

func newSteppedRecording(t *testing.T) *steppedRecording {
	t.Helper()
	r := newRecordingFromItsStart(t)
	greetingBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
	if err != nil {
		t.Fatal(err)
	}
	response := cannedHandshakeResponse41(t, 1, false)
	r.handshake = int64(len(response))
	r.push(
		fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf},
		fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: response},
		fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: handshakeChunks, Bytes: cannedOK(t, 2, greeting.CapabilityFlags)})
	return r
}

// newRecordingFromItsStart is a steppedRecording that nothing was pushed to yet,
// its handshake neither.
func newRecordingFromItsStart(t *testing.T) *steppedRecording {
	t.Helper()
	r := &steppedRecording{v2Harness: newV2Harness(t), t: t, leftOut: &orphanSpans{}, ended: make(chan struct{})}
	core, logs := observer.New(zapcore.DebugLevel)
	r.logs, r.logger, r.sess.Logger = logs, zap.New(core), zap.New(core)
	r.mocks = make(chan *models.Mock, 1024)
	r.sess.Mocks = r.mocks
	r.sess.Orphans = r.leftOut
	r.sess.Mgr = syncMock.New(nil)
	r.sess.OnStop = func(time.Time) { r.stops.Add(1) }
	r.sess.OnPendingCleared = func() { r.cleared.Store(r.sess.ClientStream.Consumed()) }
	return r
}

// ordered gives the session a producer that has captured client and server, and
// says which of them it has put on their streams.
func (r *steppedRecording) ordered(client, server []fakeconn.Chunk) {
	r.order = newTestStreamOrder(append(append([]fakeconn.Chunk{}, client...), server...))
	r.order.put[fakeconn.FromClient] = r.handshake
	r.sess.Order = r.order.StreamedBefore
}

func (r *steppedRecording) start(ctx context.Context) {
	ctx, r.cancel = context.WithCancel(ctx)
	r.sess.Ctx, r.sess.RecordingDone = ctx, ctx.Done()
	go func() {
		defer close(r.ended)
		r.err = recordV2NoPanic(r.t, ctx, r.logger, r.sess)
	}()
	r.t.Cleanup(func() {
		r.cancel()
		_ = r.sess.ClientStream.Close()
		_ = r.sess.DestStream.Close()
		<-r.ended
	})
}

// push puts chunks on their streams, until the recorder has returned.
func (r *steppedRecording) push(chunks ...fakeconn.Chunk) {
	for _, c := range chunks {
		if c.ReadAt.IsZero() {
			c.ReadAt = time.Now()
		}
		ch := r.clientCh
		if c.Dir == fakeconn.FromDest {
			ch = r.destCh
		}
		select {
		case ch <- c:
			if r.order != nil {
				r.order.queued(c)
			}
		case <-r.ended:
			return
		}
	}
}

// until waits for the recorder to get to what, which done reports, or to return.
func (r *steppedRecording) until(what string, done func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(time.Millisecond) {
		select {
		case <-r.ended:
			return
		default:
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the recorder never got to: %s", what)
		}
	}
}

// waitsHolding reports whether the recorder waits for the client's next chunk
// with an exchange it has not recorded.
func (r *steppedRecording) waitsHolding() bool {
	waiting, _ := r.sess.ClientStream.Waiting()
	return waiting && !r.sess.ClientStream.HeldFrom().IsZero()
}

// recorded takes the mocks recorded since it was last called.
func (r *steppedRecording) recorded() []*models.Mock {
	var mocks []*models.Mock
	for {
		select {
		case m := <-r.mocks:
			mocks = append(mocks, m)
		default:
			return mocks
		}
	}
}

// finish waits for RecordV2 to return, and is what it recorded.
func (r *steppedRecording) finish() recording {
	r.t.Helper()
	select {
	case <-r.ended:
	case <-time.After(time.Minute):
		r.t.Fatal("RecordV2 is still running a minute after the last chunk")
	}
	return recording{mocks: r.recorded(), err: r.err, returned: true, logs: r.logs, leftOut: r.leftOut, mgr: r.sess.Mgr, stops: r.stops.Load()}
}

func byteCount(chunks []fakeconn.Chunk) int64 {
	n := 0
	for _, c := range chunks {
		n += len(c.Bytes)
	}
	return int64(n)
}

// A connection loses one whole response under a client that pipelines, and one
// client chunk reaches the recorder late: only once it has read every command
// before that one and dealt with the last. However late the chunk is, no command
// is recorded with another's rows. Taking the empty stream for "the client sent
// nothing" recorded everything held, 85 wrong mocks with chunk 125 late.
func TestRecordV2_WholeResponseDropped_ALateClientChunkIsNotTakenForNone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// uncounted: the response before the lost one has number 1, so the
		// next command's floor drops it too.
		uncounted bool
		late      []int
	}{
		{"response lost", false, []int{42, 85, 125}},
		{"response lost after one numbered 1", true, []int{41, 42, 85, 125, 128}},
	} {
		for _, late := range tc.late {
			for _, ordered := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/late=%d/order=%v", tc.name, late, ordered), func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, 300)
					client, server := buildSlidingPipelineChunks(xs, 2)
					client, server = renumberByteOffset(client, server, map[int]bool{41: true})
					if tc.uncounted {
						server[40].ConnSeq = 1
					}
					r := newSteppedRecording(t)
					if ordered {
						r.ordered(client, server)
					}
					r.start(context.Background())
					var pushing sync.WaitGroup
					pushing.Go(func() { r.push(server...) })
					r.push(client[:late]...)
					before := r.handshake + byteCount(client[:late])
					r.until("the late chunk", func() bool {
						if ordered {
							// It asks the producer, which tells it to wait.
							waiting, _ := r.sess.ClientStream.Waiting()
							return waiting && r.sess.ClientStream.Consumed() == before
						}
						return r.cleared.Load() == before
					})
					r.push(client[late:]...)
					rec := r.finish()
					pushing.Wait()
					if w := checkWrong(rec.mocks); len(w) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
					}
					requireWholeDropStopped(t, rec)
				})
			}
		}
	}
}

// A client that waits for each answer loses the response to q1, so q1 reads the
// answer to q2, and q2 never reaches the recorder. Whatever keeps it from
// learning of q2, q1 is not recorded with that answer: the recording stops, and
// q1 is left out by name.
func TestRecordV2_WholeResponseDropped_ACommandThatNeverArrivesLeavesTheExchangeOut(t *testing.T) {
	t.Parallel()
	type order = func(r *steppedRecording) (int64, bool, <-chan struct{})
	never := make(chan struct{})
	wait := func(*steppedRecording) (int64, bool, <-chan struct{}) { return 0, false, never }
	closeReader := func(r *steppedRecording) { _ = r.sess.ClientStream.Close() }
	stopAndClose := func(r *steppedRecording) { r.cancel(); closeReader(r) }
	endStream := func(r *steppedRecording) { close(r.clientCh) }
	for _, tc := range []struct {
		name string
		// order is what the producer says of q2; nil, it does not say its order.
		order order
		// end ends the client's stream: before the answer q1 reads, or else once
		// the recorder waits for q2.
		end    func(*steppedRecording)
		before bool
	}{
		{"no order, reader closed", nil, closeReader, false},
		{"told to wait, reader closed", wait, closeReader, false},
		{"told to wait, reader closed at the stop", wait, stopAndClose, false},
		{"told to wait, reader already closed at the stop", wait, stopAndClose, true},
		{"refused, stream ended", func(*steppedRecording) (int64, bool, <-chan struct{}) { return 0, false, nil }, endStream, false},
		{"stream ended short of what the producer put on it", func(r *steppedRecording) (int64, bool, <-chan struct{}) {
			return r.sess.ClientStream.Consumed() + 1, true, nil
		}, endStream, true},
		{"stream ended, and the producer finds it lost bytes", func(r *steppedRecording) (int64, bool, <-chan struct{}) {
			r.sess.MarkCaptureLoss()
			return r.sess.ClientStream.Consumed(), true, nil
		}, endStream, true},
		{"stream ended, and the producer finds a second loss", func(r *steppedRecording) (int64, bool, <-chan struct{}) {
			r.sess.MarkCaptureLoss()
			r.sess.MarkMockIncomplete(lostSend)
			return r.sess.ClientStream.Consumed(), true, nil
		}, func(r *steppedRecording) { r.sess.MarkCaptureLoss(); endStream(r) }, true},
		{"stream ended, and the producer had found it lost bytes", func(r *steppedRecording) (int64, bool, <-chan struct{}) {
			return r.sess.ClientStream.Consumed(), true, nil
		}, func(r *steppedRecording) {
			r.sess.MarkCaptureLoss()
			r.sess.MarkMockIncomplete(lostSend)
			endStream(r)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireLeftOutUnproven(t, func(r *steppedRecording, answer fakeconn.Chunk) {
				if tc.order != nil {
					r.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return tc.order(r) }
				}
				if tc.before {
					r.until("the answer to q1", func() bool { waiting, _ := r.sess.DestStream.Waiting(); return waiting })
					tc.end(r)
					r.push(answer)
					return
				}
				r.push(answer)
				r.until("the wait for q2", r.waitsHolding)
				tc.end(r)
			})
		})
	}

	// The stream stays open: the producer finds the loss as it is asked again.
	t.Run("told to wait, then the producer finds it lost bytes", func(t *testing.T) {
		t.Parallel()
		requireLeftOutUnproven(t, func(r *steppedRecording, answer fakeconn.Chunk) {
			var lost atomic.Bool
			changed := make(chan struct{})
			r.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) {
				if !lost.Load() {
					return 0, false, changed
				}
				r.sess.MarkCaptureLoss()
				return r.sess.ClientStream.Consumed(), true, nil
			}
			r.push(answer)
			r.until("the wait for q2", r.waitsHolding)
			lost.Store(true)
			close(changed)
		})
	})
}

// A client that keeps two commands in flight loses the answer to q1 whole, and
// q5 never reaches the recorder, so each of q1 to q4 has read the next one's
// answer and none is left over. The recorder waits on its producer's order, and
// the producer finds that it lost q5: while the recorder waits, or as it is asked
// again, on a connection flagged for the lost answer or not. That everything it
// has is on the stream is then true and proves nothing.
func TestRecordV2_WholeResponseDropped_AProducerThatLostACommandProvesNothing(t *testing.T) {
	t.Parallel()
	loss := func(r *steppedRecording) { r.sess.MarkCaptureLoss() }
	both := func(r *steppedRecording) {
		r.sess.MarkCaptureLoss()
		r.sess.MarkMockIncomplete(lostSend)
	}
	no := func(*steppedRecording) {}
	for _, tc := range []struct {
		name                   string
		before, waiting, asked func(*steppedRecording)
	}{
		{"flagged while it waits", no, loss, no},
		{"marked while it waits", no, both, no},
		{"found as it is asked", no, no, loss},
		{"flagged before, marked while it waits", loss, both, no},
		{"flagged before, found as it is asked", loss, no, both},
	} {
		for _, ends := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream ends=%v", tc.name, ends), func(t *testing.T) {
				t.Parallel()
				xs, checkWrong := selectOnlyTraffic(t, 6)
				client, server := buildSlidingPipelineChunks(xs, 2)
				server = append(server[:1:1], server[2:]...)
				r := newSteppedRecording(t)
				var found atomic.Bool
				changed := make(chan struct{})
				r.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) {
					if !found.Load() {
						return 0, false, changed
					}
					tc.asked(r)
					return r.sess.ClientStream.Consumed(), true, nil
				}
				tc.before(r)
				r.push(client[:5]...)
				r.start(context.Background())
				r.push(server...)
				through := r.handshake + byteCount(client[:5])
				r.until("the wait for q5", func() bool {
					waiting, _ := r.sess.ClientStream.Waiting()
					return waiting && r.sess.ClientStream.Consumed() == through
				})
				tc.waiting(r)
				found.Store(true)
				if ends {
					close(r.clientCh)
				} else {
					close(changed)
				}
				rec := r.finish()
				if w := checkWrong(rec.mocks); len(w) > 0 {
					t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				requireWholeDropStopped(t, rec)
				requireLeftOutForOrder(t, rec.logs)
			})
		}
	}
}

// A connection loses one whole answer and a later command, and nothing says so:
// the producer has handed on all it has, and does not know of the loss. The
// commands and answers left are as many as each other, and the client's next
// command is numbered after the last answer. The count of the server's bytes
// still shows the lost answer, so neither that command nor the stream's end
// confirms the pairs shifted by it. Lost together with its own answer, a command
// of a client that waits for each one shifts nothing, and only it is missing.
func TestRecordV2_WholeResponseDropped_ALaterCommandDoesNotConfirmAShiftedAnswer(t *testing.T) {
	t.Parallel()
	const burst, n = 6, 9 // six commands pipelined, then three one by one
	for depth := 1; depth <= 3; depth++ {
		for answer := 1; answer < burst-1; answer++ {
			for command := answer; command < burst; command++ {
				if depth > 1 && command == answer {
					continue // a pipelined command after them hides which was lost
				}
				for i, then := range []string{"more commands", "the stream ends", "more commands, no order", "the stream ends, no order"} {
					t.Run(fmt.Sprintf("depth=%d/answer=%d/command=%d/%s", depth, answer, command, then), func(t *testing.T) {
						t.Parallel()
						ends, ordered := i%2 == 1, i < 2
						sent := n
						if ends {
							sent = burst
						}
						xs, checkWrong := selectOnlyTraffic(t, sent)
						client, server := buildSlidingPipelineChunks(xs[:burst], depth)
						last := server[burst-1].ConnSeq
						for i := burst; i < sent; i++ {
							client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: last + 1, Bytes: xs[i].command})
							last += 2
							server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: last, Bytes: bytes.Join(xs[i].reply, nil)})
						}
						client, server = renumberByteOffset(client, server, map[int]bool{answer: true})
						client = append(client[:command:command], client[command+1:]...)

						r := newSteppedRecording(t)
						if ordered {
							r.ordered(client, server)
						}
						r.start(context.Background())
						var pushing sync.WaitGroup
						pushing.Go(func() { r.push(client[:burst-1]...) })
						r.push(server[:burst-1]...)
						pushing.Wait()
						through := r.handshake + byteCount(client[:burst-1])
						r.until("the end of the burst", func() bool {
							waiting, _ := r.sess.ClientStream.Waiting()
							return waiting && r.sess.ClientStream.Consumed() == through
						})
						r.push(client[burst-1:]...)
						r.push(server[burst-1:]...)
						r.closeStreams()
						rec := r.finish()
						if w := checkWrong(rec.mocks); len(w) > 0 {
							t.Fatalf("recorded %d wrong mock(s); first: %s (RecordV2 = %v)", len(w), w[0], rec.err)
						}
						if command == answer {
							if got := queryMocks(rec.mocks); got != sent-1 || rec.stops != 0 {
								t.Fatalf("queryMocks = %d, stops = %d, want %d and 0; RecordV2 = %v", got, rec.stops, sent-1, rec.err)
							}
							return
						}
						requireWholeDropStopped(t, rec)
					})
				}
			}
		}
	}
}

// The same for a PREPARE, on a connection joined mid-stream whose framing is
// assumed: its answer is lost, and the next PREPARE too, so it reads that one's
// statement id. It is held until the next answer settles its framing, whether the
// command after it is there already or not, and that answer shows the bytes
// missing. A healthy PREPARE is recorded, also when its last bytes come late.
func TestRecordV2_WholeResponseDropped_APrepareDoesNotTakeALaterPreparesAnswer(t *testing.T) {
	t.Parallel()
	def := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "?", OrgName: "?", FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong)})
	for _, lost := range []bool{true, false} {
		reply := bytes.Join(prepareOK(lost, [][]byte{def}, nil), nil)
		for _, late := range []bool{true, false} {
			t.Run(fmt.Sprintf("lost=%v/next command late=%v", lost, late), func(t *testing.T) {
				t.Parallel()
				xs, _ := selectOnlyTraffic(t, 1)
				// Two calls whose answers count bytes and say nothing of the framing.
				ping, pong := wrapPacket([]byte{mysql.COM_PING}, 0), wrapPacket([]byte{mysql.OK, 0, 0, 2, 0, 0, 0}, 1)
				j := newJoinedMidStream(t)
				j.h.sess.Order = nil
				copied := uint32(1000)
				client := func(b []byte) fakeconn.Chunk {
					return fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, ReadAt: j.at(), Bytes: b}
				}
				server := func(b []byte) fakeconn.Chunk {
					copied += uint32(len(b))
					return fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, ReadAt: j.at(), Bytes: b}
				}
				for range 2 {
					j.h.clientCh <- client(ping)
					j.h.destCh <- server(pong)
				}
				prepare := client(wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT id FROM t WHERE a = ?"...), 0))
				if lost {
					copied += uint32(len(reply)) // its answer; the next PREPARE is lost as well
				}
				answer := []fakeconn.Chunk{server(reply)}
				if !lost {
					// One read of the server's bytes, handed on in two chunks.
					eof := len(reply) - 9
					rest := answer[0]
					answer[0].Bytes, rest.Bytes = reply[:eof], reply[eof:]
					answer = append(answer, rest)
				}
				next, last := client(xs[0].command), server(bytes.Join(xs[0].reply, nil))

				done := make(chan error, 1)
				go func() { done <- recordV2NoPanic(t, j.ctx, j.h.logger, j.h.sess) }()
				j.h.clientCh <- prepare
				if !late {
					j.h.clientCh <- next
				}
				j.h.destCh <- answer[0]
				if late {
					through := int64(2*len(ping) + len(prepare.Bytes))
					for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
						if waiting, _ := j.h.sess.ClientStream.Waiting(); waiting && j.h.sess.ClientStream.Consumed() == through {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("the recorder never waited for the command after the PREPARE")
						}
					}
					j.h.clientCh <- next
				}
				for _, c := range append(answer[1:], last) {
					j.h.destCh <- c
				}
				j.h.closeStreams()
				var err error
				select {
				case err = <-done:
				case <-time.After(time.Minute):
					t.Fatal("RecordV2 is still running a minute after the last chunk")
				}
				prepares := 0
				for len(j.h.mocks) > 0 {
					if m := <-j.h.mocks; m.Spec.Metadata["requestOperation"] == mysql.CommandStatusToString(mysql.COM_STMT_PREPARE) {
						prepares++
					}
				}
				if lost && (prepares != 0 || !errors.Is(err, ErrFramingLost)) {
					t.Fatalf("%d PREPARE(s) recorded, RecordV2 = %v, want none and ErrFramingLost", prepares, err)
				}
				if !lost && (prepares != 1 || err != nil) {
					t.Fatalf("%d PREPARE(s) recorded, RecordV2 = %v, want 1 and nil", prepares, err)
				}
			})
		}
	}
}

// requireLeftOutUnproven records q0 and its answer, then q1, whose answer is
// lost, and has lose hand on the answer to q2 in its place. It requires q0
// recorded, and the recording stopped at q1 with q1 left out for it.
func requireLeftOutUnproven(t *testing.T, lose func(r *steppedRecording, answer fakeconn.Chunk)) {
	t.Helper()
	xs, checkWrong := selectOnlyTraffic(t, 3)
	xs[1].reply = nil
	client, server := onTheWire(xs, 1<<14)
	r := newSteppedRecording(t)
	r.push(client[0], server[0], client[1])
	r.start(context.Background())
	through := r.handshake + byteCount(client[:2])
	r.until("q1", func() bool { return r.sess.ClientStream.Consumed() == through })
	lose(r, server[1])
	rec := r.finish()
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1: q0, whose answer nothing disputes", got)
	}
	if r.sess.RecordingStopping() {
		// RecordV2 returns no error at the recording's stop.
		if rec.err != nil {
			t.Fatalf("RecordV2 = %v at the recording's stop, want nil", rec.err)
		}
		rec.err = ErrFramingLost
	}
	requireWholeDropStopped(t, rec)
	requireLeftOutForOrder(t, rec.logs)
	if !r.sess.HasCaptureLoss() {
		t.Fatal("the session does not say it lost bytes of the connection")
	}
}

// lostSend is what a test's producer says of a client command it lost.
const lostSend = "a send was lost"

// requireLeftOutForOrder requires one exchange reported left out, for a client
// whose order nothing could say, or for the producer's own mark, made before.
func requireLeftOutForOrder(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	if leftOutFor(logs, "mysql_overlap_order_interrupted: ")+leftOutFor(logs, lostSend+": ") != 1 {
		for _, e := range logs.All() {
			t.Logf("%s %v", e.Message, e.ContextMap()["reason"])
		}
		t.Fatal("no one exchange was left out for the order nothing could say")
	}
}

// The same for a PREPARE held for its framing, on a connection joined
// mid-stream: the client's reader is closed at the recording's stop while the
// producer still says to wait. The PREPARE is left out by name, not recorded.
func TestRecordV2_PostTLS_APrepareWhoseOrderIsNeverKnownIsLeftOut(t *testing.T) {
	t.Parallel()
	def := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "?", OrgName: "?", FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong)})
	reply := prepareOK(false, [][]byte{def}, nil) // PREPARE_OK, its definition, EOF
	j := newJoinedMidStream(t)
	logs := j.observe()
	leftOut := &orphanSpans{}
	j.h.sess.Orphans = leftOut
	never := make(chan struct{})
	j.h.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return 0, false, never }
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	j.h.sess.Ctx = ctx
	j.exchange(wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT id FROM t WHERE a = ?"...), 0), reply[:len(reply)-1])
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, ctx, j.h.logger, j.h.sess) }()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if waiting, _ := j.h.sess.ClientStream.Waiting(); waiting {
			break
		}
	}
	cancel()
	_ = j.h.sess.ClientStream.Close()
	_ = j.h.sess.DestStream.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RecordV2 = %v at the recording's stop, want nil", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("RecordV2 is still running a minute after the client's reader was closed")
	}
	for len(j.h.mocks) > 0 {
		if m := <-j.h.mocks; m.Spec.Metadata["type"] != "config" {
			t.Fatalf("a %s mock was recorded", m.Spec.Metadata["requestOperation"])
		}
	}
	requireLeftOutForOrder(t, logs)
	if leftOut.count() == 0 {
		t.Fatal("the PREPARE left out has no span")
	}
}

// The recording stops while a pipelined command is still in its producer's hand:
// captured, and not on the stream yet. The stop alone settles nothing: the
// producer hands the command on, and both exchanges are recorded with nothing
// left out.
func TestRecordV2_AStopWithAPipelinedCommandInHandLosesNothing(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"never", "while it waits", "before it starts"} {
		t.Run("stop "+stop, func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, 2)
			client, server := buildSlidingPipelineChunks(xs, 2)
			r := newSteppedRecording(t)
			r.ordered(client, server)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stop == "before it starts" {
				cancel()
			}
			r.start(ctx)
			r.push(client[0], server[0])
			r.until("the wait for the command in hand", r.waitsHolding)
			if stop == "while it waits" {
				cancel()
			}
			// The producer queues the command, and it reaches the stream after.
			_, waits := r.sess.ClientStream.Waiting()
			r.order.queued(client[1])
			r.until("the wait for the command queued", func() bool {
				waiting, n := r.sess.ClientStream.Waiting()
				return waiting && n > waits
			})
			client[1].ReadAt = time.Now()
			r.clientCh <- client[1]
			r.push(server[1])
			r.closeStreams()
			rec := r.finish()
			if w := checkWrong(rec.mocks); len(w) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
			}
			if got := queryMocks(rec.mocks); got != 2 {
				t.Fatalf("queryMocks = %d, want 2; RecordV2 = %v", got, rec.err)
			}
			if r.sess.HasCaptureLoss() || rec.leftOut.count() != 0 || rec.mgr.MocksLeftOut() != 0 {
				t.Fatalf("loss=%v, %d span(s) and %d mock(s) left out, want none", r.sess.HasCaptureLoss(), rec.leftOut.count(), rec.mgr.MocksLeftOut())
			}
		})
	}
}

// A healthy client that waits for each answer, on a connection whose producer
// cannot say its order. An answer of several chunks leaves room for a command
// before its last one, so each exchange is held until the next command's own
// number shows there was none. Every exchange is recorded, the last one as the
// client's stream ends; while the connection is open that one is held, and so is
// the capture's watermark (FakeConn.HeldFrom), which must not pass it.
func TestRecordV2_NoOrder_EachExchangeIsRecordedOnceTheNextCommandProvesIt(t *testing.T) {
	t.Parallel()
	const n = 20
	xs, checkWrong := selectOnlyTraffic(t, n)
	client, server := onTheWire(xs, 7)
	r := newSteppedRecording(t)
	r.start(context.Background())
	var pushing sync.WaitGroup
	pushing.Go(func() { r.push(server...) })
	r.push(client...)
	pushing.Wait()
	all := r.handshake + byteCount(client)
	r.until("the end of the last answer", func() bool {
		waiting, _ := r.sess.ClientStream.Waiting()
		return waiting && r.cleared.Load() == all
	})
	open := r.recorded()
	if got := queryMocks(open); got != n-1 {
		t.Fatalf("queryMocks = %d while the connection is open, want %d", got, n-1)
	}
	if got := r.sess.ClientStream.HeldFrom(); !got.Equal(client[n-1].ReadAt) {
		t.Fatalf("HeldFrom = %v, want the held command's %v", got, client[n-1].ReadAt)
	}
	r.closeStreams()
	rec := r.finish()
	if rec.err != nil && !errors.Is(rec.err, io.EOF) {
		t.Fatalf("RecordV2 = %v", rec.err)
	}
	mocks := append(open, rec.mocks...)
	if w := checkWrong(mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(mocks); got != n {
		t.Fatalf("queryMocks = %d, want %d", got, n)
	}
	if rec.leftOut.count() != 0 || !r.sess.ClientStream.HeldFrom().IsZero() {
		t.Fatalf("%d exchange(s) left out, HeldFrom = %v, want none and nothing held", rec.leftOut.count(), r.sess.ClientStream.HeldFrom())
	}
}

// While the recorder waits on its producer's order, the exchange in hand holds
// the capture's watermark: a wait on the client's stream would otherwise read as
// "done with everything so far". Once the producer says nothing is missing, the
// exchange is recorded, on a connection still open.
func TestRecordV2_TheWatermarkIsHeldWhileTheProducersOrderIsAwaited(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 1)
	client, server := onTheWire(xs, 32)
	r := newSteppedRecording(t)
	var settled atomic.Bool
	changed := make(chan struct{})
	r.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) {
		if settled.Load() {
			return r.sess.ClientStream.Consumed(), true, nil
		}
		return 0, false, changed
	}
	r.start(context.Background())
	r.push(client...)
	r.push(server...)
	r.until("the wait for the order", func() bool {
		waiting, _ := r.sess.ClientStream.Waiting()
		return waiting && r.sess.ClientStream.Consumed() > r.handshake
	})
	if got := r.sess.ClientStream.HeldFrom(); !got.Equal(client[0].ReadAt) {
		t.Fatalf("HeldFrom = %v while the order is awaited, want the command's %v", got, client[0].ReadAt)
	}
	if got := queryMocks(r.recorded()); got != 0 {
		t.Fatalf("queryMocks = %d while the order is awaited, want 0", got)
	}
	settled.Store(true)
	close(changed)
	r.until("the exchange recorded", func() bool { return r.sess.ClientStream.HeldFrom().IsZero() })
	mocks := r.recorded()
	if w := checkWrong(mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(mocks); got != 1 {
		t.Fatalf("queryMocks = %d once the order is known, want 1", got)
	}
}

// Chunks numbered by the server's byte count give number 1 to an answer that
// ends where that count wraps, every 2 GiB, and the producer refuses to say what
// came before it. That is no loss: the answer waits for the next command, which
// proves it, and a healthy connection records everything. With the answer before
// it lost, the same refusal must not let the shifted pair through either.
func TestRecordV2_AnAnswerThatEndsWhereTheByteCountWraps(t *testing.T) {
	t.Parallel()
	const n, wraps = 40, 10 // answer 10 ends at the wrap
	for _, tc := range []struct {
		name string
		lost map[int]bool
		late int // the client chunk that comes only once the exchange before it was dealt with
		want int
	}{
		{"healthy", nil, wraps + 1, n},
		{"the answer before it lost", map[int]bool{wraps - 1: true}, wraps, wraps - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, n)
			client, server := onTheWire(xs, 1<<14)
			client, server = renumberByteOffset(client, server, tc.lost)
			wrap := &server[wraps-len(tc.lost)]
			by := wrap.ConnSeq
			for _, cs := range [][]fakeconn.Chunk{client, server} {
				for i := range cs {
					cs[i].ConnSeq -= by
				}
			}
			wrap.ConnSeq = 1

			r := newSteppedRecording(t)
			r.ordered(client, server)
			// The handshake is numbered long before the first command, whose
			// number is past 2^31 here: compared with it, it reads as after it.
			r.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
				if seq == 1 {
					return 0, false, nil
				}
				return r.order.StreamedBefore(dir, seq)
			}
			r.start(context.Background())
			var pushing sync.WaitGroup
			pushing.Go(func() { r.push(server...) })
			r.push(client[:tc.late]...)
			before := r.handshake + byteCount(client[:tc.late])
			r.until("the late command", func() bool { return r.cleared.Load() == before })
			r.push(client[tc.late:]...)
			pushing.Wait()
			r.closeStreams()
			rec := r.finish()
			if w := checkWrong(rec.mocks); len(w) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
			}
			if got := queryMocks(rec.mocks); got != tc.want {
				t.Fatalf("queryMocks = %d, want %d; RecordV2 = %v", got, tc.want, rec.err)
			}
			if tc.lost != nil {
				requireWholeDropStopped(t, rec)
			} else if rec.stops != 0 || rec.leftOut.count() != 0 {
				t.Fatalf("stops = %d, %d exchange(s) left out, want none: nothing was lost", rec.stops, rec.leftOut.count())
			}
		})
	}
}

// The connection's last answer ends where the byte count wraps, and the client
// closes. Its number says nothing of what came before it, the producer refuses,
// and no command follows to prove it: a healthy connection's last exchange is
// left out, and the recording reported stopped there. Nothing is recorded wrong.
func TestRecordV2_TheLastAnswerEndsWhereTheByteCountWraps(t *testing.T) {
	t.Parallel()
	const n = 10
	xs, checkWrong := selectOnlyTraffic(t, n)
	client, server := onTheWire(xs, 1<<14)
	client, server = renumberByteOffset(client, server, nil)
	by := server[n-1].ConnSeq
	for _, cs := range [][]fakeconn.Chunk{client, server} {
		for i := range cs {
			cs[i].ConnSeq -= by
		}
	}
	server[n-1].ConnSeq = 1
	r := newSteppedRecording(t)
	r.sess.Order = func(_ fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
		if seq == 1 {
			return 0, false, nil
		}
		return r.handshake + byteCount(client), true, nil
	}
	r.push(client...)
	r.start(context.Background())
	r.push(server...)
	r.closeStreams()
	rec := r.finish()
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(rec.mocks); got != n-1 {
		t.Fatalf("queryMocks = %d, want %d", got, n-1)
	}
	requireWholeDropStopped(t, rec)
	requireLeftOutForOrder(t, rec.logs)
}

// A server that closes as it answers the last command: the client's read takes the
// FIN with the answer, and the count that numbers the read takes the FIN for one
// byte more. That is no loss, and the exchange is recorded. Bytes missing before
// that answer are, and so is one byte missing from any read but the last, which no
// FIN explains.
func TestRecordV2_TheServerClosesWithItsLastAnswer(t *testing.T) {
	t.Parallel()
	const none = -1
	for _, tc := range []struct {
		name string
		n    int
		// depth is how many commands the client keeps in flight; answer and
		// command are the ones the capture lost.
		depth, answer, command int
		// The read that brings answer at, and all after it, count by bytes more
		// than the server sent.
		at, by int
		want   int
		stops  bool
		// Only the producer's flag shows the loss.
		flag bool
	}{
		{"one by one", 6, 1, none, none, 5, 1, 6, false, false},
		{"pipelined", 6, 2, none, none, 5, 1, 6, false, false},
		{"its only answer", 1, 1, none, none, 0, 1, 1, false, false},
		{"an exchange lost whole before it", 6, 1, 4, 4, 5, 1, 5, false, false},
		{"the answer is a later command's", 6, 1, 4, 5, 5, 1, 4, true, false},
		{"the answer is a later command's, pipelined", 6, 2, 1, 5, 5, 1, 0, true, false},
		{"the first answer is a later command's", 2, 1, 0, 1, 1, 1, 0, true, true},
		{"two bytes missing", 6, 1, none, none, 5, 2, 5, true, false},
		{"one byte missing from an earlier read", 6, 2, none, none, 4, 1, 0, true, false},
	} {
		for _, order := range []string{"none", "says", "says, and flags the count"} {
			if tc.flag && order != "says, and flags the count" {
				continue
			}
			t.Run(fmt.Sprintf("%s/order=%s", tc.name, order), func(t *testing.T) {
				t.Parallel()
				xs, checkWrong := selectOnlyTraffic(t, tc.n)
				client, server := buildSlidingPipelineChunks(xs, tc.depth)
				client, server = renumberByteOffset(client, server, nil)
				from := server[tc.at].ConnSeq
				for _, cs := range [][]fakeconn.Chunk{client, server} {
					for i := range cs {
						if cs[i].ConnSeq >= from {
							cs[i].ConnSeq += uint32(tc.by) << 1
						}
					}
				}
				if tc.answer != none {
					server = append(server[:tc.answer:tc.answer], server[tc.answer+1:]...)
					client = append(client[:tc.command:tc.command], client[tc.command+1:]...)
				}
				r := newSteppedRecording(t)
				var flagged atomic.Bool
				if order != "none" {
					r.ordered(client, server)
				}
				if order == "says, and flags the count" {
					// The producer counts the server's bytes too, and finds the last
					// read short while the recorder asks about it.
					says, last := r.sess.Order, server[len(server)-1].ConnSeq
					r.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
						if seq == last {
							r.sess.MarkCaptureLoss()
							flagged.Store(true)
						}
						return says(dir, seq)
					}
				}
				r.push(client...)
				r.push(server...)
				r.closeStreams()
				r.start(context.Background())
				rec := r.finish()
				if w := checkWrong(rec.mocks); len(w) > 0 {
					t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				if got := queryMocks(rec.mocks); got != tc.want {
					t.Fatalf("queryMocks = %d, want %d; RecordV2 = %v", got, tc.want, rec.err)
				}
				if tc.stops {
					requireWholeDropStopped(t, rec)
				} else if rec.err != nil || rec.stops != 0 || r.sess.HasCaptureLoss() != flagged.Load() {
					t.Fatalf("RecordV2 = %v, stops = %d, loss = %v, want none", rec.err, rec.stops, r.sess.HasCaptureLoss())
				}
			})
		}
	}
}

// A client keeps two commands in flight and q2 is lost, so q3 reads q2's answer.
// Every byte of the server is there, and the count of them says so. Only the
// producer knows, and says it with the flag and the mark as it is asked about that
// answer. The recording stops there: q4, sent after that answer, would confirm it.
func TestRecordV2_ACommandTheProducerLostIsNotForTheByteCountToJudge(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 5)
	client, server := buildSlidingPipelineChunks(xs, 2)
	client, server = renumberByteOffset(client, server, nil)
	client = append(client[:2:2], client[3:]...)
	r := newSteppedRecording(t)
	r.ordered(client, server)
	var found atomic.Bool
	says, about := r.sess.Order, server[2].ConnSeq
	r.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
		end, ok, changed := says(dir, seq)
		if ok && seq == about {
			r.sess.MarkCaptureLoss()
			r.sess.MarkMockIncomplete(lostSend)
			found.Store(true)
		}
		return end, ok, changed
	}
	r.push(client[:3]...)
	r.push(server[:3]...)
	r.start(context.Background())
	r.until("the producer finds q2 lost", found.Load)
	r.push(client[3:]...)
	r.push(server[3:]...)
	r.closeStreams()
	rec := r.finish()
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(rec.mocks); got != 2 {
		t.Fatalf("queryMocks = %d, want 2; RecordV2 = %v", got, rec.err)
	}
	requireWholeDropStopped(t, rec)
}

// A loss flag set alone is for bytes of the server, so the recorder goes by its
// own count of those: once a read has confirmed that the connection is numbered
// by it, or where the count lacks no more than the server's FIN.
func TestConnLossTracker_Tells(t *testing.T) {
	t.Parallel()
	read := func(seq uint32, n int) fakeconn.Chunk {
		return fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq, Bytes: make([]byte, n)}
	}
	command := fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: []byte("c")}
	for _, tc := range []struct {
		name   string
		chunks []fakeconn.Chunk
		want   bool
	}{
		{"nothing read", nil, false},
		{"the first read whole, not confirmed yet", []fakeconn.Chunk{command, read(1010<<1, 10)}, false},
		{"the first read short of the FIN", []fakeconn.Chunk{command, read(1011<<1, 10)}, true},
		{"the first read short of two bytes", []fakeconn.Chunk{command, read(1012<<1, 10)}, false},
		{"confirmed", []fakeconn.Chunk{command, read(1010<<1, 10), read(1020<<1, 10)}, true},
		{"confirmed, then not a count of bytes", []fakeconn.Chunk{command, read(1010<<1, 10), read(1020<<1, 10), read(1030<<1|1, 10)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			count := newConnLossTracker()
			for _, c := range tc.chunks {
				count.observe(c)
			}
			if got := count.tells(); got != tc.want {
				t.Fatalf("tells = %v, want %v", got, tc.want)
			}
		})
	}
}

// After a response the recorder cannot frame (a COM_FIELD_LIST's), it takes up the
// next command. The capture loses that one's answer whole, and the command after
// it, so the answer it reads is a later command's, and the order confirms it: it
// starts after the command, and the server's next bytes after the client's next.
// The bytes missing say it is not the command's. With nothing lost, or with one
// command lost together with its own answer, every other exchange is recorded,
// however many chunks the server's reads come in.
func TestRecordV2_WholeResponseDropped_TheExchangeTakenUpDoesNotTakeALaterAnswer(t *testing.T) {
	t.Parallel()
	const n, up = 6, 2 // the exchange taken up is SELECT 2, or a PREPARE in its place
	def := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "?", OrgName: "?", FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong)})
	fieldList := exchange{command: wrapPacket(append([]byte{0x04}, "sessions\x00"...), 0), reply: frame(append(sessionColumns(t, "payload"), eofPayload))}
	prepare := func(q string, id byte) exchange {
		reply := prepareOK(false, [][]byte{def}, nil)
		copy(reply[0][5:9], []byte{id, 0, 0, 0})
		return exchange{command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, q...), 0), reply: reply}
	}
	stmtClose := wrapPacket([]byte{mysql.COM_STMT_CLOSE, 9, 0, 0, 0}, 0)
	for _, kind := range []string{"SELECT", "PREPARE"} {
		for _, lost := range []string{"nothing", "its answer and the next command", "the exchange", "the next exchange"} {
			for _, between := range []bool{false, true} {
				for i := range 4 {
					ordered, chunks := i%2 == 0, 1+i/2*2
					t.Run(fmt.Sprintf("%s/%s lost/a command without an answer after it=%v/order=%v/chunks=%d", kind, lost, between, ordered, chunks), func(t *testing.T) {
						t.Parallel()
						xs, checkWrong := selectOnlyTraffic(t, n)
						if kind == "PREPARE" {
							xs[up], xs[up+1] = prepare("SELECT a FROM t WHERE id = ?", 1), prepare("SELECT b FROM t WHERE id = ?", 2)
						}
						// The PREPARE's framing is assumed, on a connection
						// joined mid-stream, so its answer is held (heldPrepare).
						j := newJoinedMidStream(t)
						copied, sent := uint32(1000), int64(0)
						client := func(b []byte, lost bool) {
							if !lost {
								sent += int64(len(b))
								j.h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, ReadAt: j.at(), Bytes: b}
							}
						}
						server := func(reply [][]byte, lost bool) {
							b := bytes.Join(reply, nil)
							copied += uint32(len(b))
							for i := 0; i < chunks && !lost; i++ {
								j.h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, ReadAt: j.at(), Bytes: b[len(b)*i/chunks : len(b)*(i+1)/chunks]}
							}
						}
						for i, x := range xs {
							if i == up {
								client(fieldList.command, false)
								server(fieldList.reply, false)
							}
							double := lost == "its answer and the next command"
							whole := lost == "the exchange" && i == up || lost == "the next exchange" && i == up+1
							client(x.command, whole || double && i == up+1)
							server(x.reply, whole || double && i == up)
							if between && (i == up && !double || i == up+1 && double) {
								client(stmtClose, false) // after the answer it reads
							}
						}
						j.h.sess.Order = nil
						if ordered {
							j.h.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return sent, true, nil }
						}
						mocks, err := j.run(t)
						if w := checkWrong(mocks); len(w) > 0 {
							t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
						}
						answered := 0
						for _, m := range mocks {
							if len(m.Spec.MySQLResponses) == 0 {
								continue
							}
							answered++
							if ok, prepared := m.Spec.MySQLResponses[0].Message.(*mysql.StmtPrepareOkPacket); prepared {
								if q := m.Spec.MySQLRequests[0].Message.(*mysql.StmtPreparePacket).Query; (ok.StatementID == 1) != strings.Contains(q, "SELECT a") {
									t.Fatalf("%q recorded statement %d", q, ok.StatementID)
								}
							}
						}
						want := map[string]int{"nothing": n, "its answer and the next command": up, "the exchange": n - 1, "the next exchange": n - 1}[lost]
						if answered != want {
							t.Fatalf("%d exchanges recorded, want %d; RecordV2 = %v", answered, want, err)
						}
						if stopped := errors.Is(err, ErrFramingLost); stopped != (want == up) || stopped != j.h.sess.HasCaptureLoss() {
							t.Fatalf("RecordV2 = %v, loss = %v", err, j.h.sess.HasCaptureLoss())
						}
					})
				}
			}
		}
	}
}

// One read of the server's bytes may come in several chunks of one number. The
// first of them, looked at to settle a PREPARE before it, is not a read short of
// bytes: the rest is still to come. Every exchange is recorded.
func TestRecordV2_AnAnswerInSeveralChunksAfterAPrepareIsNoLoss(t *testing.T) {
	t.Parallel()
	def := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "?", OrgName: "?", FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong)})
	ping := exchange{command: wrapPacket([]byte{mysql.COM_PING}, 0), reply: [][]byte{wrapPacket([]byte{mysql.OK, 0, 0, 2, 0, 0, 0}, 1)}}
	for _, deprecateEOF := range []bool{true, false} {
		for _, chunks := range []int{1, 2, 4} {
			for _, ordered := range []bool{true, false} {
				t.Run(fmt.Sprintf("deprecateEOF=%v/chunks=%d/order=%v", deprecateEOF, chunks, ordered), func(t *testing.T) {
					t.Parallel()
					xs := []exchange{ping, ping, ping,
						{command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "INSERT INTO t VALUES (?)"...), 0), reply: prepareOK(deprecateEOF, [][]byte{def}, nil)},
						{command: cannedCOMQuery(t, 0, "SELECT v FROM t"), reply: resultSet(deprecateEOF, [][]byte{def}, [][]byte{textRowPayload("0"), textRowPayload("1")})},
						ping}
					j := newJoinedMidStream(t)
					copied, sent := uint32(1000), int64(0)
					client := func(x exchange) {
						sent += int64(len(x.command))
						j.h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, ReadAt: j.at(), Bytes: x.command}
					}
					server := func(x exchange, chunks int) {
						b := bytes.Join(x.reply, nil)
						copied += uint32(len(b))
						for i := range chunks {
							j.h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, ReadAt: j.at(), Bytes: b[len(b)*i/chunks : len(b)*(i+1)/chunks]}
						}
					}
					for _, x := range xs[:2] {
						client(x)
						server(x, 1)
					}
					client(xs[2]) // and the PREPARE at once
					client(xs[3])
					server(xs[2], 1)
					server(xs[3], 1)
					client(xs[4])
					server(xs[4], chunks)
					client(xs[5])
					server(xs[5], 1)
					j.h.sess.Order = nil
					if ordered {
						j.h.sess.Order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return sent, true, nil }
					}
					mocks, err := j.run(t)
					if len(mocks) != len(xs) || err != nil {
						t.Fatalf("%d of %d exchanges recorded, RecordV2 = %v", len(mocks), len(xs), err)
					}
				})
			}
		}
	}
}

// A client sends more commands at once than the hold keeps, and one read brings
// all their answers but the first two. The second was lost, so that read has each
// command read the next one's answer, and its count is short: the hold's cap
// releases none of them. With nothing lost, however many chunks the read comes in,
// all are recorded.
func TestRecordV2_WholeResponseDropped_TheHoldsCapReleasesNoAnswerOfAReadShortOfBytes(t *testing.T) {
	t.Parallel()
	const n = maxOverlapHold + 40
	for _, lost := range []bool{true, false} {
		for _, chunks := range []int{1, 7} {
			t.Run(fmt.Sprintf("lost=%v/chunks=%d", lost, chunks), func(t *testing.T) {
				t.Parallel()
				xs, checkWrong := selectOnlyTraffic(t, n)
				copied := uint32(1000)
				var client, server []fakeconn.Chunk
				for _, x := range xs {
					client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, Bytes: x.command})
				}
				read := func(xs []exchange, chunks int) {
					var b []byte
					for _, x := range xs {
						b = append(b, bytes.Join(x.reply, nil)...)
					}
					copied += uint32(len(b))
					for i := range chunks {
						server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, Bytes: b[len(b)*i/chunks : len(b)*(i+1)/chunks]})
					}
				}
				read(xs[:1], 1)
				read(xs[1:2], 1)
				if lost {
					server = server[:1]
				}
				read(xs[2:], chunks)
				rec := recordPushedWithSessionOpt(t, client, server, true, time.Minute, true, nil, nil, "", nil)
				if w := checkWrong(rec.mocks); len(w) > 0 {
					t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				if lost {
					requireWholeDropStopped(t, rec)
				} else if got := queryMocks(rec.mocks); got != n || rec.err != nil || rec.stops != 0 {
					t.Fatalf("queryMocks = %d, stops = %d, RecordV2 = %v, want %d, 0 and nil", got, rec.stops, rec.err, n)
				}
			})
		}
	}
}

// What proves that no client chunk captured before number 10 is still to come,
// and what does not.
func TestClientHasCommandBefore(t *testing.T) {
	t.Parallel()
	chunk := func(seq uint32) func(*v2Harness) {
		return func(h *v2Harness) {
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seq, Bytes: []byte("c")}
		}
	}
	empty := func(*v2Harness) {}
	ended := func(h *v2Harness) { close(h.clientCh) }
	closed := func(h *v2Harness) { _ = h.sess.ClientStream.Close() }
	expired := func(h *v2Harness) { _ = h.sess.ClientStream.SetReadDeadline(time.Now().Add(-time.Second)) }
	flagged := func(stream func(*v2Harness)) func(*v2Harness) {
		return func(h *v2Harness) { h.sess.MarkCaptureLoss(); stream(h) }
	}
	marked := func(stream func(*v2Harness)) func(*v2Harness) {
		return func(h *v2Harness) { h.sess.MarkMockIncomplete(lostSend); stream(h) }
	}
	type order = func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{})
	allRead := func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return 0, true, nil }
	refuses := func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return 0, false, nil }
	never := make(chan struct{})
	waits := func(fakeconn.Direction, uint32) (int64, bool, <-chan struct{}) { return 0, false, never }
	for _, tc := range []struct {
		name   string
		stream func(*v2Harness)
		order  order
		want   clientOrder
		err    error
	}{
		{"chunk before", chunk(9), nil, clientBefore, nil},
		{"chunk after", chunk(11), nil, clientNone, nil},
		{"chunk with no number", chunk(0), nil, clientUnknown, fakeconn.ErrUnnumbered},
		{"no order, empty", empty, nil, clientUnknown, nil},
		{"no order, ended", ended, nil, clientNone, nil},
		{"no order, closed", closed, nil, clientUnknown, fakeconn.ErrClosed},
		{"all read, empty", empty, allRead, clientNone, nil},
		{"all read, ended", ended, allRead, clientNone, nil},
		{"all read, closed", closed, allRead, clientNone, nil},
		{"all read, deadline", expired, allRead, clientNone, nil},
		{"all read, loss flag from before, empty", flagged(empty), allRead, clientNone, nil},
		{"all read, loss flag from before, ended", flagged(ended), allRead, clientNone, nil},
		{"all read, marked with nothing lost, empty", marked(empty), allRead, clientNone, nil},
		{"all read, marked with nothing lost, ended", marked(ended), allRead, clientNone, nil},
		{"all read, marked for a loss before, empty", flagged(marked(empty)), allRead, clientUnknown, nil},
		{"all read, marked for a loss before, ended", flagged(marked(ended)), allRead, clientUnknown, io.EOF},
		{"no order, marked for a loss before, ended", flagged(marked(ended)), nil, clientUnknown, io.EOF},
		{"marked for a loss before, chunk after", flagged(marked(chunk(11))), allRead, clientNone, nil},
		{"refused, chunk before", chunk(9), refuses, clientBefore, nil},
		{"refused, empty", empty, refuses, clientUnknown, nil},
		{"refused, ended", ended, refuses, clientUnknown, io.EOF},
		{"told to wait, ended", ended, waits, clientUnknown, io.EOF},
		{"told to wait, closed", closed, waits, clientUnknown, fakeconn.ErrClosed},
		{"told to wait, deadline", expired, waits, clientUnknown, fakeconn.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			h.sess.Order = tc.order
			tc.stream(h)
			got, err := clientHasCommandBefore(h.sess, newConnLossTracker(), 10)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("clientHasCommandBefore = %v, %v; want %v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
