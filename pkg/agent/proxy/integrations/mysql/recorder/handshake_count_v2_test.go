package recorder

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// The rows below start connections in different ways, numbered in every way a
// producer numbers its chunks. The count of the server's bytes
// (connLossTracker) is taken over from the handshake only where the handshake
// proved it, so that it finds what is lost at the first command, and never says
// that a healthy connection lost anything.

// numbering is how a producer numbers a connection's chunks
// (fakeconn.Chunk.ConnSeq).
type numbering int

const (
	// byBytes counts the server's bytes taken so far, times two, and adds one
	// for the client's chunks.
	byBytes numbering = iota
	// oneByOne counts the chunks of both directions, as the relay does.
	oneByOne
	// unordered gives every chunk number 1, as on a decrypted TLS stream.
	unordered
	// joinedByBytes is byBytes after a handshake put in front of a connection
	// joined mid-stream, which has no numbers.
	joinedByBytes
	// byRecordBytes is byBytes on a connection that goes over to TLS, where the
	// bytes counted are the records' and those handed on are what was decrypted
	// from them. No producer does this.
	byRecordBytes
)

// wireStep is one write of the client's bytes, or one read of the server's, in
// the order they happened.
type wireStep struct {
	dir  fakeconn.Direction
	b    []byte
	cuts int // how many chunks it is handed on in; 0 is one
	lost bool
	fin  bool // the read took the server's FIN too, which the count takes for a byte
}

func sends(b []byte) wireStep      { return wireStep{dir: fakeconn.FromClient, b: b} }
func reads(b ...[]byte) wireStep   { return wireStep{dir: fakeconn.FromDest, b: bytes.Join(b, nil)} }
func lostStep(s wireStep) wireStep { s.lost = true; return s }

// connectionStart is how a connection gets to its first command.
type connectionStart struct {
	name  string
	how   numbering
	steps []wireStep
	// tls says that the connection goes over to TLS after its second step, in
	// the stream recorded.
	tls bool
	// copied is what the count of the server's bytes starts at; 0 is 1000.
	copied uint32
	// decrypted is set for the stream of a TLS hook, which starts after the
	// greeting; joined, for one that starts at a command.
	decrypted, joined bool
	// from is the first answer whose loss the count of the server's bytes shows:
	// 0 where the handshake proved it. never is for numbers that count no bytes.
	from int
}

const never = 1 << 30

func connectionStarts(t *testing.T) []connectionStart {
	t.Helper()
	native, sha2 := cannedHandshakeV10(t), cannedSha2Greeting(t)
	const caps = uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_SSL | mysql.CLIENT_SECURE_CONNECTION)
	ok := func(seq byte) []byte { return cannedOK(t, seq, caps) }
	login := cannedHandshakeResponse41(t, 1, false)
	sha2Login := func(seq byte, tls bool) []byte {
		return cannedHR41(t, seq, tls, string(mysql.CachingSha2), scramble)
	}
	key := wrapPacket(append([]byte{mysql.AuthMoreData}, "-----BEGIN PUBLIC KEY-----\nMIIB\n-----END PUBLIC KEY-----\n"...), 4)
	cached := wrapPacket([]byte{mysql.AuthMoreData, byte(mysql.FastAuthSuccess)}, 2)

	plain := []wireStep{reads(native), sends(login), reads(ok(2))}
	fullAuth := []wireStep{reads(sha2), sends(sha2Login(1, false)), reads(fullAuthRequest(2)),
		sends(wrapPacket([]byte{0x02}, 3)), reads(key), sends(wrapPacket(rsaEncrypted, 5)), reads(ok(6))}
	upgraded := []wireStep{reads(sha2), sends(cannedSSLRequest(t, 1)), sends(sha2Login(2, true)),
		reads(fullAuthRequest(3)), sends(clearPassword(4)), reads(ok(5))}
	size := func(steps []wireStep) (n uint32) {
		for _, s := range steps {
			if s.dir == fakeconn.FromDest {
				n += uint32(len(s.b))
			}
		}
		return n
	}
	return []connectionStart{
		{name: "plain", steps: plain},
		{name: "plain, the greeting in two reads", steps: append([]wireStep{reads(native[:30]), reads(native[30:])}, plain[1:]...)},
		{name: "plain, each packet's header read first", steps: []wireStep{reads(native[:4]), reads(native[4:]), sends(login), reads(ok(2)[:4]), reads(ok(2)[4:])}},
		{name: "plain, an auth switch", steps: []wireStep{reads(sha2), sends(sha2Login(1, false)), reads(switchTo(string(mysql.Native), 2)),
			sends(wrapPacket(bytes.Repeat([]byte{0xAB}, 20), 3)), reads(ok(4))}},
		{name: "plain, a cached password", steps: []wireStep{reads(sha2), sends(sha2Login(1, false)), reads(cached), reads(ok(3))}},
		{name: "plain, a cached password, in one read", steps: []wireStep{reads(sha2), sends(sha2Login(1, false)), reads(cached, ok(3))}},
		{name: "plain, a full authentication", steps: fullAuth},
		{name: "plain, a full authentication whose last read ends where the count wraps", steps: fullAuth, copied: 1<<31 - size(fullAuth), from: 2},
		{name: "plain, the greeting ends where the count wraps", steps: plain, copied: 1<<31 - uint32(len(native)), from: 1},
		{name: "plain, the count wraps in the last read", steps: plain, copied: 1<<31 - size(plain) + 3},
		{name: "plain, through the relay", how: oneByOne, steps: plain, from: never},
		{name: "plain, through the relay, the greeting in two reads", how: oneByOne, steps: append([]wireStep{reads(native[:30]), reads(native[30:])}, plain[1:]...), from: never},
		{name: "plain, a full authentication through the relay", how: oneByOne, steps: fullAuth, from: never},
		{name: "TLS in the stream, through the relay", how: oneByOne, steps: upgraded, tls: true, from: never},
		{name: "TLS in the stream, the greeting in two reads", how: oneByOne, steps: append([]wireStep{reads(sha2[:30]), reads(sha2[30:])}, upgraded[1:]...), tls: true, from: never},
		{name: "TLS in the stream, numbered by the bytes of its records", how: byRecordBytes, steps: upgraded, tls: true, from: never},
		{name: "a decrypted stream", how: unordered, steps: upgraded[2:], decrypted: true, from: never},
		{name: "a decrypted stream joined at a command", how: unordered, decrypted: true, joined: true, from: never},
		{name: "joined, a handshake put in front of it", how: joinedByBytes, steps: plain, from: 1},
		{name: "joined at a command, numbered by the server's bytes", decrypted: true, joined: true, from: 1},
		{name: "joined at a command, numbered one by one", how: oneByOne, decrypted: true, joined: true, from: never},
		{name: "joined, with no order", how: unordered, steps: plain, from: never},
	}
}

// chunks are the chunks of the connection's start and of what follows, each
// direction's in the order it was captured, without those the capture lost.
func (s connectionStart) chunks(commands []wireStep) (client, server []fakeconn.Chunk) {
	copied, captured, tick := s.copied, uint64(0), 0
	if copied == 0 {
		copied = 1000
	}
	for i, step := range append(append([]wireStep{}, s.steps...), commands...) {
		if step.dir == fakeconn.FromDest {
			copied += uint32(len(step.b))
			if s.how == byRecordBytes && i >= 2 {
				copied += 29 // a record's header, its type and its tag
			}
			if step.fin {
				copied++
			}
		} else if s.how == byRecordBytes && i == 2 {
			copied += 2500 // the server's side of the TLS handshake
		}
		n := max(1, step.cuts)
		for k := range n {
			captured++
			seq := copied << 1
			if step.dir == fakeconn.FromClient {
				seq |= 1
			}
			switch {
			case s.how == oneByOne:
				seq = fakeconn.ConnSeqOf(captured)
			case s.how == unordered, s.how == joinedByBytes && i < len(s.steps), seq == 0:
				seq = 1
			}
			tick++
			at := wireBase.Add(time.Duration(tick) * time.Millisecond)
			c := fakeconn.Chunk{Dir: step.dir, ConnSeq: seq, Bytes: step.b[len(step.b)*k/n : len(step.b)*(k+1)/n], ReadAt: at, WrittenAt: at}
			switch {
			case step.lost:
			case step.dir == fakeconn.FromClient:
				client = append(client, c)
			default:
				server = append(server, c)
			}
		}
	}
	return client, server
}

// record records the connection. ordered gives it a producer that says its order
// (Session.Order), but for number 1, which it cannot place.
func (s connectionStart) record(t *testing.T, commands []wireStep, ordered bool) recording {
	t.Helper()
	client, server := s.chunks(commands)
	r := newRecordingFromItsStart(t)
	ctx := context.Background()
	if s.decrypted {
		ctx = postTLSCtx(t, cannedSha2Greeting(t), cannedSSLRequest(t, 1), wireBase, 3306)
		if s.joined {
			j := newJoinedMidStream(t)
			ctx, r.sess.Opts, r.sess.JoinedMidConnection = j.ctx, j.h.sess.Opts, true
		}
	}
	if ordered {
		r.ordered(client, server)
		r.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
			if seq == 1 {
				return 0, false, nil
			}
			return r.order.StreamedBefore(dir, seq)
		}
	}
	if s.tls {
		// The relay's answer to the recorder's request to upgrade. What it read
		// up to the SSLRequest came before it, and the rest after.
		sslRequest := client[0].ReadAt.Add(time.Microsecond)
		go func() {
			select {
			case d := <-r.dirs:
				r.acks <- directive.Ack{Kind: d.Kind, OK: true, BoundaryReadAt: sslRequest, BoundaryWrittenAt: sslRequest}
			case <-r.ended:
			}
		}()
	}
	r.start(ctx)
	var pushing sync.WaitGroup
	pushing.Go(func() { r.push(server...) })
	r.push(client...)
	pushing.Wait()
	r.closeStreams()
	return r.finish()
}

// commandTraffic is n commands of a client that keeps depth in flight, and their
// answers, one read each. step may change each of them: command i, or its answer.
func commandTraffic(xs []exchange, depth int, step func(i int, answer bool, s wireStep) wireStep) []wireStep {
	var steps []wireStep
	sent := 0
	for i := range xs {
		for ; sent < len(xs) && sent < i+depth; sent++ {
			steps = append(steps, step(sent, false, sends(xs[sent].command)))
		}
		steps = append(steps, step(i, true, reads(xs[i].reply...)))
	}
	return steps
}

// lossAt is what a connection loses: commands and answers, by number.
type lossAt struct {
	name              string
	commands, answers []int
	// recorded is how many of 24 exchanges are recorded, and goesOn whether the
	// recording goes on after the loss.
	recorded int
	goesOn   bool
	// from is the first answer the count has to know of to show it.
	from int
}

func (l lossAt) of(i int, answer bool, s wireStep) wireStep {
	for _, lost := range map[bool][]int{false: l.commands, true: l.answers}[answer] {
		s.lost = s.lost || i == lost
	}
	return s
}

func TestRecordV2_TheByteCountOverTheHandshake(t *testing.T) {
	t.Parallel()
	const n = 24
	for _, start := range connectionStarts(t) {
		orders := []bool{false, true}
		if start.how == unordered {
			orders = orders[:1] // there is none to say
		}
		for _, ordered := range orders {
			name := fmt.Sprintf("%s/order=%v/", start.name, ordered)
			for _, tc := range []struct {
				name  string
				n     int
				depth int
				cuts  int // the chunks each answer comes in
				fin   bool
			}{
				{"healthy, one by one", n, 1, 1, false},
				{"healthy, each answer in three chunks", n, 1, 3, false},
				{"healthy, pipelined", n, 3, 1, false},
				{"healthy, pipelined, each answer in three chunks", n, 3, 3, false},
				{"healthy, the server closes with its only answer", 1, 1, 1, true},
				{"healthy, the server closes with its only answer, in three chunks", 1, 1, 3, true},
				{"healthy, no command", 0, 1, 1, false},
			} {
				if start.joined && tc.n == 0 {
					continue // it starts at a command
				}
				t.Run(name+tc.name, func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, tc.n)
					rec := start.record(t, commandTraffic(xs, tc.depth, func(i int, answer bool, s wireStep) wireStep {
						if answer {
							s.cuts, s.fin = tc.cuts, tc.fin && i == tc.n-1
						}
						return s
					}), ordered)
					if w := checkWrong(rec.mocks); len(w) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
					}
					if got := queryMocks(rec.mocks); got != tc.n || rec.err != nil || rec.stops != 0 || rec.leftOut.count() != 0 {
						t.Fatalf("recorded %d of %d; RecordV2 = %v, stops = %d, %d left out; nothing was lost", got, tc.n, rec.err, rec.stops, rec.leftOut.count())
					}
				})
			}
			for _, tc := range []lossAt{
				{"the first command lost", []int{0}, nil, n - 1, true, 0},
				{"the first command lost, then an answer and the next command", []int{0, 7}, []int{6}, 5, false, 0},
				{"the first answer and the second command lost", []int{1}, []int{0}, 0, false, 0},
				{"an answer and the next command lost", []int{7}, []int{6}, 6, false, 6},
				{"the second answer and the third command lost", []int{2}, []int{1}, 1, false, 1},
			} {
				if tc.from < start.from {
					continue // nothing shows it
				}
				t.Run(name+tc.name, func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, n)
					rec := start.record(t, commandTraffic(xs, 1, tc.of), ordered)
					if w := checkWrong(rec.mocks); len(w) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
					}
					if got := queryMocks(rec.mocks); got != tc.recorded {
						t.Fatalf("recorded %d, want %d; RecordV2 = %v", got, tc.recorded, rec.err)
					}
					if !tc.goesOn {
						requireWholeDropStopped(t, rec)
					} else if rec.err != nil || rec.stops != 0 {
						t.Fatalf("RecordV2 = %v, stops = %d, want it to go on", rec.err, rec.stops)
					}
				})
			}
		}
	}
}

// The count goes on into the command phase only from a last read that has exactly
// the bytes its number says, on a connection whose numbers never said anything
// else.
func TestConnLossTracker_StartCommands(t *testing.T) {
	t.Parallel()
	read := func(seq uint32, n int) fakeconn.Chunk {
		return fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq, Bytes: make([]byte, n)}
	}
	send := func(seq uint32) fakeconn.Chunk {
		return fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seq, Bytes: []byte("c")}
	}
	greeting, login := read(1000<<1, 80), send(1000<<1|1)
	for _, tc := range []struct {
		name   string
		chunks []fakeconn.Chunk
		want   bool
	}{
		{"nothing read", nil, false},
		{"one read, with nothing to count from", []fakeconn.Chunk{greeting, login}, false},
		{"the last read whole", []fakeconn.Chunk{greeting, login, read(1011<<1, 11)}, true},
		{"the last read whole, in two chunks", []fakeconn.Chunk{greeting, login, read(1011<<1, 4), read(1011<<1, 7)}, true},
		{"the last read short", []fakeconn.Chunk{greeting, login, read(1012<<1, 11)}, false},
		{"more read than counted", []fakeconn.Chunk{greeting, login, read(1010<<1, 11)}, false},
		{"a last read too short for a packet", []fakeconn.Chunk{greeting, login, read(1004<<1, 4)}, false},
		{"the last read at the wrap", []fakeconn.Chunk{greeting, login, read(1011<<1, 11), read(1, 11)}, false},
		{"numbers that stopped counting bytes", []fakeconn.Chunk{greeting, login, read(1011<<1, 11), send(8), read(9, 11)}, false},
		{"no order", []fakeconn.Chunk{read(1, 80), send(1), read(1, 11)}, false},
		{"numbered one by one", []fakeconn.Chunk{read(1, 80), send(2), read(3, 11)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			count := newConnLossTracker()
			for _, c := range tc.chunks {
				count.observe(c)
			}
			count.startCommands()
			if got := count.hadByteMode; got != tc.want {
				t.Fatalf("hadByteMode = %v, want %v", got, tc.want)
			}
			// What it finds lost right after, in a read numbered from the last.
			count.follow(1011<<1 | 1)
			count.observe(read(1111<<1, 50))
			if got := count.lostSince(); got != tc.want {
				t.Fatalf("lostSince = %v, want %v", got, tc.want)
			}
		})
	}
}

// The first command of a connection joined at it is read before the command phase
// starts, and is what the first answer is counted from.
func TestConnLossTracker_StartCommandsAtTheFirstCommand(t *testing.T) {
	t.Parallel()
	count := newConnLossTracker()
	count.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: []byte("c")})
	count.startCommands()
	count.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1011 << 1, Bytes: make([]byte, 11)})
	count.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1111 << 1, Bytes: make([]byte, 50)})
	if !count.hadByteMode {
		t.Fatal("the first answer has the bytes its number says, and did not confirm the count")
	}
}
