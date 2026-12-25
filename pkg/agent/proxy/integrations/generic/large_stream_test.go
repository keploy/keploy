package generic

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"regexp"
	"runtime"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// fakeClock drives decodeGeneric with deterministic virtual time (zero time.Sleep).
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(base time.Time) *fakeClock { return &fakeClock{now: base} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AdvanceTo(t time.Time) {
	c.mu.Lock()
	if t.After(c.now) {
		c.now = t
	}
	c.mu.Unlock()
}

type scriptedChunk struct {
	at   time.Duration // offset from clock base when bytes become readable
	data []byte
	eof  bool // if true, return io.EOF (with data if non-empty)
}

// scriptedConn delivers scriptedChunks driven purely by fakeClock and
// SetReadDeadline (zero sleeps, zero wall-clock dependency).
type scriptedConn struct {
	clock   *fakeClock
	base    time.Time
	chunks  []scriptedChunk
	idx     int
	onWrite func([]byte)

	mu                sync.Mutex
	deadline          time.Time
	deadlines         []time.Time
	eofDelivered      bool
	deadlinesAfterEOF int
	writes            [][]byte
}

func newScriptedConn(clock *fakeClock, base time.Time, chunks []scriptedChunk) *scriptedConn {
	return &scriptedConn{clock: clock, base: base, chunks: chunks}
}

func (c *scriptedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.eofDelivered {
		return 0, io.EOF
	}
	if c.idx >= len(c.chunks) {
		if !c.deadline.IsZero() {
			c.clock.AdvanceTo(c.deadline)
		}
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	}
	ch := c.chunks[c.idx]
	availAt := c.base.Add(ch.at)
	now := c.clock.Now()
	// If the current read deadline expires strictly before the next chunk arrives
	// (or has already passed before now while the chunk is still in the future),
	// advance virtual time to the deadline and return timeout.
	if !c.deadline.IsZero() && !availAt.Before(c.deadline) && (availAt.After(now) || !c.deadline.After(now)) {
		if c.deadline.After(now) {
			c.clock.AdvanceTo(c.deadline)
		}
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	}
	if availAt.After(now) {
		c.clock.AdvanceTo(availAt)
	}
	c.idx++
	n := copy(p, ch.data)
	if n < len(ch.data) {
		// Re-queue remaining portion of oversized chunk at same timestamp.
		rem := scriptedChunk{at: ch.at, data: ch.data[n:], eof: ch.eof}
		c.idx--
		c.chunks[c.idx] = rem
		return n, nil
	}
	if ch.eof {
		c.eofDelivered = true
		return n, io.EOF
	}
	return n, nil
}

func (c *scriptedConn) Write(p []byte) (int, error) {
	cp := append([]byte(nil), p...)
	c.mu.Lock()
	c.writes = append(c.writes, cp)
	fn := c.onWrite
	c.mu.Unlock()
	if fn != nil {
		fn(cp)
	}
	return len(p), nil
}

func (c *scriptedConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.eofDelivered {
		c.deadlinesAfterEOF++
	}
	c.deadline = t
	c.deadlines = append(c.deadlines, t)
	return nil
}

func (c *scriptedConn) unreadNow() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	var n int64
	for i := c.idx; i < len(c.chunks); i++ {
		if !c.base.Add(c.chunks[i].at).After(now) {
			n += int64(len(c.chunks[i].data))
		} else {
			break
		}
	}
	return n
}

func (c *scriptedConn) Close() error        { return nil }
func (c *scriptedConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (c *scriptedConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *scriptedConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *scriptedConn) SetWriteDeadline(t time.Time) error { return nil }

func withFakeFramingHooks(t *testing.T, clock *fakeClock, unread func(net.Conn) int64) {
	t.Helper()
	origNow := nowFn
	origUnread := unreadBytesFn
	nowFn = clock.Now
	unreadBytesFn = unread
	t.Cleanup(func() {
		nowFn = origNow
		unreadBytesFn = origUnread
	})
}

// naiveRecordedBytes decodes each mock's request pieces into a plain byte slice
// using only util.DecodeBase64 / string concatenation (zero reuse of production
// framing helpers).
func naiveRecordedBytes(mocks []*models.Mock) [][]byte {
	var recs [][]byte
	for _, m := range mocks {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		var joined []byte
		ok := true
		for _, p := range m.Spec.GenericRequests {
			if len(p.Message) != 1 {
				ok = false
				break
			}
			msg := p.Message[0]
			switch msg.Type {
			case models.String:
				joined = append(joined, msg.Data...)
			case binaryPayload:
				dec, err := util.DecodeBase64(msg.Data)
				if err != nil {
					ok = false
					break
				}
				joined = append(joined, dec...)
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if ok && len(joined) > 0 {
			recs = append(recs, joined)
		}
	}
	return recs
}

// naiveLongestPrefixEnd finds the largest byte offset <= len(buf) where any
// recording in recs matches buf[0:len(r)] verbatim.
func naiveLongestPrefixEnd(buf []byte, recs [][]byte) int {
	best := 0
	for _, r := range recs {
		if len(r) <= len(buf) && len(r) > best && bytes.HasPrefix(buf, r) {
			best = len(r)
		}
	}
	return best
}

// naiveIsTailChain reports whether tail is a non-empty concatenation of
// recordings in recs using a simple independent memoized recursion.
func naiveIsTailChain(tail []byte, recs [][]byte) bool {
	if len(tail) == 0 {
		return false
	}
	memo := make(map[int]bool, len(tail))
	var dfs func(off int) bool
	dfs = func(off int) bool {
		if off == len(tail) {
			return true
		}
		if v, seen := memo[off]; seen {
			return v
		}
		memo[off] = false
		for _, r := range recs {
			if len(r) > 0 && off+len(r) <= len(tail) && bytes.HasPrefix(tail[off:], r) {
				if dfs(off + len(r)) {
					memo[off] = true
					return true
				}
			}
		}
		return false
	}
	return dfs(0)
}

// referenceModelFrames simulates the pure single-timer cut specification on a
// sequence of (arrivalTime, bytes) chunks plus final EOF using ONLY the naive
// independent helpers above (zero reuse of production framing code):
//   - Main's single quietWindow (10ms) groups contiguous reads within quietWindow
//     of the first byte of the round (and drains unread queued bytes if any).
//   - At the decision point, if 0 < lastEnd < L and buf[lastEnd:L] is a chain of
//     exact complete recordings, cut at lastEnd and carry buf[lastEnd:L] with
//     carryAt = arrival time of byte lastEnd (next round deadline = carryAt+10ms).
//   - Otherwise keep all L bytes.
func referenceModelFrames(chunks []scriptedChunk, mocks []*models.Mock) [][]byte {
	recs := naiveRecordedBytes(mocks)
	var out [][]byte
	idx := 0
	var carry []byte
	var carryTimes []time.Duration
	eof := false
	now := time.Duration(0)

	for {
		var buf []byte
		var times []time.Duration
		hasCarry := len(carry) > 0
		first := time.Duration(-1)
		if hasCarry {
			buf = append(buf, carry...)
			times = append(times, carryTimes...)
			first = times[0]
			carry = nil
			carryTimes = nil
		}
		if !eof {
			deadline := now + quietWindow
			if hasCarry {
				deadline = first + quietWindow
			}
			for {
				if idx >= len(chunks) {
					if deadline > now {
						now = deadline
					}
					eof = true
					break
				}
				ch := chunks[idx]
				if ch.at >= deadline && (ch.at > now || deadline <= now) {
					if deadline > now {
						now = deadline
					}
					if first >= 0 && deadline < first+quietWindow {
						deadline = first + quietWindow
						continue
					}
					// Check unread bytes already available at now (main's look).
					if ch.at <= now {
						// Drain all chunks available at now.
						for idx < len(chunks) && chunks[idx].at <= now {
							c := chunks[idx]
							idx++
							for range c.data {
								times = append(times, now)
							}
							buf = append(buf, c.data...)
							if c.eof {
								eof = true
								break
							}
						}
						break
					}
					break
				}
				if ch.at > now {
					now = ch.at
				}
				idx++
				if len(ch.data) > 0 {
					if first < 0 {
						first = now
					}
					for range ch.data {
						times = append(times, now)
					}
					buf = append(buf, ch.data...)
				}
				if ch.eof {
					eof = true
					break
				}
			}
		}
		if len(buf) == 0 {
			if eof {
				break
			}
			continue
		}
		lastEnd := naiveLongestPrefixEnd(buf, recs)
		if lastEnd > 0 && lastEnd < len(buf) && naiveIsTailChain(buf[lastEnd:], recs) {
			out = append(out, append([]byte(nil), buf[:lastEnd]...))
			carry = append([]byte(nil), buf[lastEnd:]...)
			carryTimes = append([]time.Duration(nil), times[lastEnd:]...)
		} else {
			out = append(out, buf)
		}
		if eof && len(carry) == 0 {
			break
		}
	}
	return out
}

// TestDecodeGenericFramingMatchesReferenceModel is a zero-sleep property test
// comparing decodeGeneric against the pure-Go reference model across arbitrary
// read splits and in-window arrival schedules (pauses crossing quietWindow
// change framing by design).
func TestDecodeGenericFramingMatchesReferenceModel(t *testing.T) {
	A := []byte("REQ-ALPHA-0001")
	B := []byte("REQ-BETA-00002")
	C := []byte("REQ-GAMMA-0003")
	S := []byte("REQ-ALPHA-") // prefix of A
	mocks := []*models.Mock{
		parityMock("mock-a", A, "AOK", true),
		parityMock("mock-b", B, "BOK", true),
		parityMock("mock-c", C, "COK", true),
		parityMock("mock-s", S, "SOK", true),
	}
	respFor := map[string]string{
		string(A): "AOK",
		string(B): "BOK",
		string(C): "COK",
		string(S): "SOK",
	}

	streams := []struct {
		name string
		wire []byte
	}{
		{"single_A", A},
		{"coalesced_AB", append(append([]byte(nil), A...), B...)},
		{"coalesced_ABC", append(append(append([]byte(nil), A...), B...), C...)},
		{"coalesced_SB", append(append([]byte(nil), S...), B...)},
		{"coalesced_SA", append(append([]byte(nil), S...), A...)},
	}

	rng := rand.New(rand.NewSource(42))
	for _, st := range streams {
		for trial := 0; trial < 8; trial++ {
			t.Run(fmt.Sprintf("%s/trial_%d", st.name, trial), func(t *testing.T) {
				// Partition st.wire into random chunks arriving strictly inside quietWindow (0..8ms).
				var chunks []scriptedChunk
				off := 0
				curAt := time.Duration(0)
				for off < len(st.wire) {
					step := 1 + rng.Intn(min(7, len(st.wire)-off))
					end := off + step
					isLast := end == len(st.wire)
					if off > 0 && curAt < 7*time.Millisecond {
						curAt += time.Duration(rng.Intn(2)) * time.Millisecond
					}
					chunks = append(chunks, scriptedChunk{
						at:   curAt,
						data: append([]byte(nil), st.wire[off:end]...),
						eof:  isLast,
					})
					off = end
				}

				wantFrames := referenceModelFrames(chunks, mocks)
				var wantResps []string
				for _, f := range wantFrames {
					r, ok := respFor[string(f)]
					if !ok {
						t.Fatalf("reference model produced unexpected frame %q", f)
					}
					wantResps = append(wantResps, r)
				}

				base := time.Unix(1_700_000_000, 0)
				clock := newFakeClock(base)
				conn := newScriptedConn(clock, base, chunks)
				withFakeFramingHooks(t, clock, func(net.Conn) int64 { return conn.unreadNow() })

				err := decodeGeneric(context.Background(), zap.NewNop(), nil, conn, nil, parityExactStore{eofStore{mocks: mocks}}, models.OutgoingOptions{})
				if err != nil {
					t.Fatalf("decodeGeneric error: %v", err)
				}
				conn.mu.Lock()
				gotWrites := conn.writes
				afterEOF := conn.deadlinesAfterEOF
				conn.mu.Unlock()

				if afterEOF != 0 {
					t.Fatalf("SetReadDeadline called %d times after io.EOF; want 0", afterEOF)
				}
				if len(gotWrites) != len(wantResps) {
					t.Fatalf("got %d responses %q, reference model wants %d %q", len(gotWrites), gotWrites, len(wantResps), wantResps)
				}
				for i := range wantResps {
					if string(gotWrites[i]) != wantResps[i] {
						t.Errorf("round %d: got %q, want %q", i, gotWrites[i], wantResps[i])
					}
				}
			})
		}
	}

	// Cross-carry arrival schedules: verify that a round carrying bytes from
	// carryAt sets its deadline to carryAt+quietWindow, so a chunk arriving
	// before carryAt+quietWindow joins the carried bytes while a chunk arriving
	// after carryAt+quietWindow starts the next round.
	Bext := []byte("-EXTENDED-TAIL")
	Bfull := append(append([]byte(nil), B...), Bext...)
	carryMocks := append(append([]*models.Mock(nil), mocks...),
		parityMock("mock-bfull", Bfull, "BFULLOK", true),
		parityMock("mock-bext", Bext, "BEXTOK", true),
	)
	carryResp := map[string]string{
		string(A):     "AOK",
		string(B):     "BOK",
		string(C):     "COK",
		string(S):     "SOK",
		string(Bfull): "BFULLOK",
		string(Bext):  "BEXTOK",
	}
	crossCarryCases := []struct {
		name   string
		chunks []scriptedChunk
		want   []string
	}{
		{
			name: "cross_carry_extension_inside_carry_window_joins",
			chunks: []scriptedChunk{
				{at: 0, data: A},
				{at: 6 * time.Millisecond, data: B},
				{at: 12 * time.Millisecond, data: Bext, eof: true},
			},
			want: []string{"AOK", "BFULLOK"},
		},
		{
			name: "cross_carry_extension_past_carry_window_splits",
			chunks: []scriptedChunk{
				{at: 0, data: A},
				{at: 6 * time.Millisecond, data: B},
				{at: 18 * time.Millisecond, data: Bext, eof: true},
			},
			want: []string{"AOK", "BOK", "BEXTOK"},
		},
		{
			name: "cross_carry_third_request_inside_carry_window_chains",
			chunks: []scriptedChunk{
				{at: 0, data: A},
				{at: 4 * time.Millisecond, data: B},
				{at: 12 * time.Millisecond, data: C, eof: true},
			},
			want: []string{"AOK", "BOK", "COK"},
		},
		{
			name: "cross_carry_third_request_past_carry_window_separate_round",
			chunks: []scriptedChunk{
				{at: 0, data: A},
				{at: 4 * time.Millisecond, data: B},
				{at: 17 * time.Millisecond, data: C, eof: true},
			},
			want: []string{"AOK", "BOK", "COK"},
		},
	}
	for _, tc := range crossCarryCases {
		t.Run(tc.name, func(t *testing.T) {
			wantFrames := referenceModelFrames(tc.chunks, carryMocks)
			var wantResps []string
			for _, f := range wantFrames {
				r, ok := carryResp[string(f)]
				if !ok {
					t.Fatalf("reference model produced unexpected frame %q", f)
				}
				wantResps = append(wantResps, r)
			}
			if len(wantResps) != len(tc.want) {
				t.Fatalf("reference model wantResps=%q != expected %q", wantResps, tc.want)
			}
			for i := range tc.want {
				if wantResps[i] != tc.want[i] {
					t.Fatalf("reference model[%d]=%q != %q", i, wantResps[i], tc.want[i])
				}
			}

			base := time.Unix(1_700_000_050, 0)
			clock := newFakeClock(base)
			conn := newScriptedConn(clock, base, tc.chunks)
			withFakeFramingHooks(t, clock, func(net.Conn) int64 { return conn.unreadNow() })

			if err := decodeGeneric(context.Background(), zap.NewNop(), nil, conn, nil, parityExactStore{eofStore{mocks: carryMocks}}, models.OutgoingOptions{}); err != nil {
				t.Fatalf("decodeGeneric error: %v", err)
			}
			conn.mu.Lock()
			gotWrites := conn.writes
			afterEOF := conn.deadlinesAfterEOF
			conn.mu.Unlock()
			if afterEOF != 0 {
				t.Fatalf("SetReadDeadline called %d times after io.EOF; want 0", afterEOF)
			}
			if len(gotWrites) != len(wantResps) {
				t.Fatalf("got %d responses %q, want %d %q", len(gotWrites), gotWrites, len(wantResps), wantResps)
			}
			for i, w := range wantResps {
				if string(gotWrites[i]) != w {
					t.Fatalf("response[%d]=%q, want %q (all=%q)", i, gotWrites[i], w, gotWrites)
				}
			}
		})
	}
}

// Head-only regression rows: these scenarios improve on origin/main and are
// expected to fail on origin/main while passing on HEAD.
func TestHeadOnlyDeterministicFraming(t *testing.T) {
	t.Run("HeadOnly_EOFCoalescedABZeroDeadlinesAfterEOF", func(t *testing.T) {
		A := parityRand(501, 4<<10)
		B := parityRand(502, 4<<10)
		AB := append(append([]byte(nil), A...), B...)
		mocks := []*models.Mock{
			parityMock("mock-a", A, "AOK", true),
			parityMock("mock-b", B, "BOK", true),
		}
		base := time.Unix(1_700_000_100, 0)
		clock := newFakeClock(base)
		conn := newScriptedConn(clock, base, []scriptedChunk{
			{at: 0, data: AB, eof: true},
		})
		withFakeFramingHooks(t, clock, func(net.Conn) int64 { return conn.unreadNow() })

		if err := decodeGeneric(context.Background(), zap.NewNop(), nil, conn, nil, parityExactStore{eofStore{mocks: mocks}}, models.OutgoingOptions{}); err != nil {
			t.Fatalf("decodeGeneric: %v", err)
		}
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if conn.deadlinesAfterEOF != 0 {
			t.Fatalf("SetReadDeadline called %d times after EOF; want 0", conn.deadlinesAfterEOF)
		}
		if len(conn.writes) != 2 || string(conn.writes[0]) != "AOK" || string(conn.writes[1]) != "BOK" {
			t.Fatalf("got writes %q; want [AOK BOK]", conn.writes)
		}
	})

	t.Run("HeadOnly_HeldExactPrefixThenPipelinedB", func(t *testing.T) {
		S := parityRand(511, 36<<10)
		B := parityRand(512, 4<<10)
		SB := append(append([]byte(nil), S...), B...)
		app, done := parityStart(t, false, []*models.Mock{
			parityMock("mock-s", S, "SOK", false),
			parityMock("mock-b", B, "BOK", true),
		}, func(c net.Conn) net.Conn {
			return &heldPast{Conn: arriving(c, len(SB)), cut: len(S), rest: len(B)}
		})
		if _, err := app.Write(SB); err != nil {
			t.Fatal(err)
		}
		readAnswer(t, app, "SOK")
		readAnswer(t, app, "BOK")
		_ = app.Close()
		awaitEnd(t, done, "HeadOnly held prefix")
	})

	t.Run("HeadOnly_HoldRequestKeptAcrossCarriedTail", func(t *testing.T) {
		A := []byte("HOLD-REQ-A-0001")
		B := []byte("HOLD-REQ-B-0002")
		AB := append(append([]byte(nil), A...), B...)
		base := time.Unix(1_700_000_250, 0)
		clock := newFakeClock(base)
		withFakeFramingHooks(t, clock, func(net.Conn) int64 { return 0 })

		// Track every Hold/Release transition; while carried B is still pending
		// after A is answered, held must stay >= 1 (never dipping to 0).
		type holdTrace struct {
			mu        sync.Mutex
			n         int
			releases  int
			zeroAfter int // number of times held dropped to 0 before all answers written
		}
		tr := &holdTrace{}
		var answeredA, answeredB bool
		holder := &callbackHolder{
			onHold: func() func() {
				tr.mu.Lock()
				tr.n++
				tr.mu.Unlock()
				var once sync.Once
				return func() {
					once.Do(func() {
						tr.mu.Lock()
						tr.n--
						tr.releases++
						if tr.n == 0 && (!answeredA || !answeredB) {
							tr.zeroAfter++
						}
						tr.mu.Unlock()
					})
				}
			},
		}
		conn := &scriptedConn{
			clock: clock,
			base:  base,
			chunks: []scriptedChunk{
				{at: 0, data: AB},
				{at: 0, eof: true},
			},
			onWrite: func(p []byte) {
				tr.mu.Lock()
				defer tr.mu.Unlock()
				if string(p) == "AOK" {
					answeredA = true
					if tr.n < 1 {
						t.Errorf("HoldRequest dropped before answering A: n=%d", tr.n)
					}
				}
				if string(p) == "BOK" {
					answeredB = true
				}
			},
		}
		ctx := integrations.WithRequestHolder(context.Background(), holder)
		db := eofStore{mocks: []*models.Mock{
			parityMock("mock-a", A, "AOK", true),
			parityMock("mock-b", B, "BOK", true),
		}}
		if err := decodeGeneric(ctx, zap.NewNop(), nil, conn, nil, db, models.OutgoingOptions{}); err != nil {
			t.Fatalf("decodeGeneric: %v", err)
		}
		if len(conn.writes) != 2 || string(conn.writes[0]) != "AOK" || string(conn.writes[1]) != "BOK" {
			t.Fatalf("got writes %q; want [AOK BOK]", conn.writes)
		}
		if tr.zeroAfter != 0 {
			t.Fatalf("HoldRequest dipped to 0 between cut A and carried B (%d times)", tr.zeroAfter)
		}
		if tr.n != 0 || tr.releases != 1 {
			t.Fatalf("after both answers: held=%d releases=%d; want held=0 releases=1", tr.n, tr.releases)
		}
	})

	t.Run("HeadOnly_DecisionPointCutUsesHeldRoundDb", func(t *testing.T) {
		S := []byte("ROUND-PREFIX-01")
		B := []byte("ROUND-SUFFIX-02")
		SB := append(append([]byte(nil), S...), B...)
		base := time.Unix(1_700_000_260, 0)
		clock := newFakeClock(base)
		withFakeFramingHooks(t, clock, func(net.Conn) int64 { return 0 })

		// Unheld outer store contains [S, B] (which would split SB into S + B),
		// while HoldToRound returns the held staging snapshot containing only [SB].
		// Reading the unheld store at the cut point would wrongly split SB and miss S.
		outer := &roundSplitStore{
			unheld: eofStore{mocks: []*models.Mock{
				parityMock("unheld-s", S, "SOK", true),
				parityMock("unheld-b", B, "BOK", true),
			}},
			held: eofStore{mocks: []*models.Mock{
				parityMock("held-sb", SB, "SBOK", true),
			}},
		}
		conn := &scriptedConn{
			clock: clock,
			base:  base,
			chunks: []scriptedChunk{
				{at: 0, data: SB},
				{at: 0, eof: true},
			},
		}
		if err := decodeGeneric(context.Background(), zap.NewNop(), nil, conn, nil, outer, models.OutgoingOptions{}); err != nil {
			t.Fatalf("decodeGeneric: %v", err)
		}
		if len(conn.writes) != 1 || string(conn.writes[0]) != "SBOK" {
			t.Fatalf("got writes %q; want [SBOK] from held round snapshot", conn.writes)
		}
	})

	t.Run("HeadOnly_ShorterCompletedWithEvidenceAndCarryDeadlineFromCarryAt", func(t *testing.T) {
		S := []byte("SHORT-REQ-001")
		A := append(append([]byte(nil), S...), []byte("-EXTENDED-TAIL")...)
		B := []byte("SECOND-REQ-002")
		mocks := []*models.Mock{
			parityMock("mock-s", S, "SOK", true),
			parityMock("mock-a", A, "AOK", true),
			parityMock("mock-b", B, "BOK", true),
		}
		base := time.Unix(1_700_000_200, 0)
		clock := newFakeClock(base)
		// S arrives at t=0ms, B arrives at t=3ms (inside quietWindow).
		// Round 1 cuts at len(S) with evidence B; carryAt = base+3ms.
		// Round 2 starts at t=10ms, so its initial deadline must be
		// carryAt + quietWindow = base+13ms (NOT roundStart + quietWindow = base+20ms).
		conn := newScriptedConn(clock, base, []scriptedChunk{
			{at: 0, data: S},
			{at: 3 * time.Millisecond, data: B},
			{at: 15 * time.Millisecond, eof: true},
		})
		withFakeFramingHooks(t, clock, func(net.Conn) int64 { return conn.unreadNow() })

		if err := decodeGeneric(context.Background(), zap.NewNop(), nil, conn, nil, parityExactStore{eofStore{mocks: mocks}}, models.OutgoingOptions{}); err != nil {
			t.Fatalf("decodeGeneric: %v", err)
		}
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if len(conn.writes) != 2 || string(conn.writes[0]) != "SOK" || string(conn.writes[1]) != "BOK" {
			t.Fatalf("got writes %q; want [SOK BOK]", conn.writes)
		}
		if len(conn.deadlines) < 2 {
			t.Fatalf("expected at least 2 deadlines, got %v", conn.deadlines)
		}
		wantCarryDeadline := base.Add(3*time.Millisecond + quietWindow)
		if !conn.deadlines[1].Equal(wantCarryDeadline) {
			t.Fatalf("carry round deadline = %v (offset %v), want carryAt+quietWindow = %v (offset %v)",
				conn.deadlines[1], conn.deadlines[1].Sub(base), wantCarryDeadline, wantCarryDeadline.Sub(base))
		}
	})

	t.Run("HeadOnly_MemoizedChainAdversarialOverlap", func(t *testing.T) {
		var mocks []*models.Mock
		for n := 1; n <= 16; n++ {
			mocks = append(mocks, parityMock(fmt.Sprintf("mock-a-%d", n), bytes.Repeat([]byte{'a'}, n), "OK", true))
		}
		pt := newPrefixTracker(mocks, true)
		// 64 'a's followed by 'b' cannot be decomposed into any chain of 'a'^n.
		// Without memoization this triggers O(2^64) backtracking.
		bad := append(bytes.Repeat([]byte{'a'}, 64), 'b')
		gotBad, stats := isCompleteChainWithStats([][]byte{bad}, 0, len(bad), pt.specs)
		if gotBad {
			t.Fatal("expected false for unmatchable trailing 'b'")
		}
		if stats.budgetExhausted {
			t.Fatalf("memoized isCompleteChain exhausted budget on adversarial overlap: %+v", stats)
		}
		if stats.pops > len(bad) {
			t.Fatalf("memoized isCompleteChain popped %d states (> len=%d); visited memoization did not bound search", stats.pops, len(bad))
		}
		if maxWork := len(bad) * 16; stats.bytesCompared > maxWork {
			t.Fatalf("memoized isCompleteChain compared %d bytes (> %d) on adversarial overlap", stats.bytesCompared, maxWork)
		}
		good := bytes.Repeat([]byte{'a'}, 64)
		if !isCompleteChain([][]byte{good}, 0, len(good), pt.specs) {
			t.Fatal("expected true for valid chain of 'a'^n")
		}
	})

	t.Run("HeadOnly_ZeroRunChainBudgetFailsClosedInLinearTime", func(t *testing.T) {
		// Adversarial O(L * R) shape: live is 512 KiB of 0x00 + 'Q'; recordings are
		// a single 0x00 byte (so every offset is reachable via visited) and 64 KiB
		// of 0x00 + 'Z' (matching 64 KiB at every offset before failing on the last byte).
		// With the linear byte-comparison budget, isCompleteChain must fail closed
		// (return false so decodeGeneric keeps all L bytes) in a few milliseconds.
		const (
			liveZeros = 512 << 10
			recZeros  = 64 << 10
		)
		live := make([]byte, liveZeros+1)
		live[liveZeros] = 'Q'
		oneZero := []byte{0}
		longRec := make([]byte, recZeros+1)
		longRec[recZeros] = 'Z'

		for _, tc := range []struct {
			name  string
			mocks []*models.Mock
		}{
			{
				name: "short_then_long",
				mocks: []*models.Mock{
					parityMock("m-zero", oneZero, "0OK", true),
					parityMock("m-long", longRec, "LOK", true),
				},
			},
			{
				name: "long_then_short",
				mocks: []*models.Mock{
					parityMock("m-long", longRec, "LOK", true),
					parityMock("m-zero", oneZero, "0OK", true),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pt := newPrefixTracker(tc.mocks, true)
				pt.Feed(live)
				if pt.lastEnd != 1 {
					t.Fatalf("lastEnd=%d, want 1", pt.lastEnd)
				}
				got, stats := isCompleteChainWithStats([][]byte{live}, pt.lastEnd, len(live), pt.specs)
				if got {
					t.Fatal("isCompleteChain returned true on unmatched zero-run + 'Q'")
				}
				remLen := len(live) - pt.lastEnd
				maxBudget := max(chainCompareMinBudget, chainCompareBudgetFactor*remLen)
				if !stats.budgetExhausted {
					t.Fatalf("expected O(L) byte budget to exhaust on adversarial zero-run; got stats=%+v", stats)
				}
				if stats.bytesCompared > maxBudget {
					t.Fatalf("isCompleteChain compared %d bytes on 512 KiB zero-run; byte budget must bound it to <= %d", stats.bytesCompared, maxBudget)
				}
				if stats.pops >= remLen/2 {
					t.Fatalf("isCompleteChain popped %d states on 512 KiB zero-run; budget must halt search well before scanning all %d offsets", stats.pops, remLen)
				}
			})
		}

		// Pin the helper-level fail-closed guards directly so mutating any
		// budget<=0 check to return true is caught deterministically.
		zero64Spec, ok := buildRecordedSpec(parityMock("m-z64", make([]byte, 64), "ZOK", true), true)
		if !ok {
			t.Fatal("buildRecordedSpec failed")
		}
		scratch := make([]byte, 32)
		bZero := 0
		r := newRecordedReader(zero64Spec.pieces)
		if r.matchNextBudgeted(make([]byte, 16), scratch, &bZero) {
			t.Fatal("matchNextBudgeted returned true with exhausted budget=0")
		}
		bHalf := 32
		twoChunks := [][]byte{make([]byte, 32), bytes.Repeat([]byte{'X'}, 32)}
		if matchSpecAt(twoChunks, 0, zero64Spec, scratch, &bHalf) {
			t.Fatal("matchSpecAt returned true after budget exhausted before mismatching second chunk")
		}
	})
}

// TestExactShingleParityAndBounds verifies bit-for-bit exact Jaccard parity
// against util.CreateShingles+util.JaccardSimilarity, per-path base64 error
// semantics, noisy pieceSimilarity non-skipping, and bounded allocations.
func TestExactShingleParityAndBounds(t *testing.T) {
	refFuzzy := func(a, b []byte) float64 {
		k := util.AdaptiveK(len(b), 3, 8, 5)
		return util.JaccardSimilarity(util.CreateShingles(a, k), util.CreateShingles(b, k))
	}

	t.Run("bit_for_bit_exact_jaccard_small_and_partitioned", func(t *testing.T) {
		rng := rand.New(rand.NewSource(99))
		for _, tc := range []struct {
			name string
			a, b []byte
		}{
			{"empty", nil, nil},
			{"shorter_than_k", []byte("ab"), []byte("ab")},
			{"exact_k_3", []byte("abc"), []byte("abc")},
			{"small_near", []byte("hello world 123456"), []byte("hello world 123457")},
			{"skewed_repeat", bytes.Repeat([]byte{'X'}, 5000), bytes.Repeat([]byte{'X'}, 50)},
			{"random_2.5MiB_partitioned", func() []byte { b := make([]byte, (2<<20)+(512<<10)); rng.Read(b); return b }(), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, b := tc.a, tc.b
				if b == nil && len(a) > 100 {
					b = parityFlip(a, 100, 8)
				}
				want := refFuzzy(a, b)
				got := fuzzyCheck(a, b)
				if got != want {
					t.Fatalf("fuzzyCheck = %.17g, ref = %.17g (must be bit-for-bit exact)", got, want)
				}
				// Verify multi-chunk streaming produces the exact same value.
				var chunks [][]byte
				for off := 0; off < len(b); off += 4093 {
					chunks = append(chunks, b[off:min(off+4093, len(b))])
				}
				gotStream := exactJaccardStreams(len(a), chunksByteStream([][]byte{a}), len(b), chunksByteStream(chunks), 0)
				if gotStream != want {
					t.Fatalf("chunked exactJaccardStreams = %.17g, ref = %.17g", gotStream, want)
				}
			})
		}
	})

	t.Run("noisy_pieceSimilarity_never_skipped_on_bytesSimilarity_early_stop", func(t *testing.T) {
		body := parityRand(601, 128)
		near := parityFlip(body, 20, 1)
		// 64 KiB random token forces |S(live)| >> |S(rec)| so bytesSimilarity
		// early-stops at threshold 0.6; noisy pieceSimilarity must STILL run.
		token := parityRand(602, 64<<10)
		m := recordedAs("noisy-small", body, []byte("REDACTED"))
		m.Noise = []string{"^" + regexp.QuoteMeta(m.Spec.GenericRequests[1].Message[0].Data) + "$"}
		if got := findBinaryMatch([]*models.Mock{m}, [][]byte{near, token}, 0.6); got != 0 {
			t.Fatalf("findBinaryMatch = %d, want 0 (noisy pieceSimilarity must not be skipped)", got)
		}
	})

	t.Run("base64_error_semantics_match_main_per_path", func(t *testing.T) {
		// "AAAA" decodes to 3 zero bytes, but "AAAA!!!!" is invalid base64:
		// no path may emit the partial decoded prefix [0,0,0].
		prefix := []byte{0, 0, 0}
		badBin := &models.Mock{Name: "bad-bin", Kind: models.GENERIC}
		badBin.Spec.GenericRequests = []models.Payload{{Message: []models.OutputBinary{{Type: binaryPayload, Data: "AAAA!!!!"}}}}
		badStr := &models.Mock{Name: "bad-str", Kind: models.GENERIC}
		badStr.Spec.GenericRequests = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AAAA!!!!"}}}}

		// Similarity: invalid base64 (binary or String) yields 0 bytes -> 0 similarity.
		if got := findBinaryMatch([]*models.Mock{badBin, badStr}, [][]byte{prefix}, 0.1); got != -1 {
			t.Fatalf("similarity matched invalid base64 prefix: got %d, want -1", got)
		}
		// Report: invalid base64 binary mock is skipped (not comparable), String mock compares verbatim.
		r := buildGenericMismatchReport(context.Background(), [][]byte{prefix}, eofStore{mocks: []*models.Mock{badBin}}, nil)
		if r.ClosestMock != "" {
			t.Fatalf("report compared invalid base64 binary mock: closest=%q, want empty", r.ClosestMock)
		}
		r2 := buildGenericMismatchReport(context.Background(), [][]byte{[]byte("AAAA!!!!")}, eofStore{mocks: []*models.Mock{badBin, badStr}}, nil)
		if r2.ClosestMock != "bad-str" {
			t.Fatalf("report String mock: closest=%q, want bad-str", r2.ClosestMock)
		}
		// Exact: invalid base64 binary mock never matches its decoded prefix.
		if got := findExactMatch([]*models.Mock{badBin}, [][]byte{prefix}, true); got != -1 {
			t.Fatalf("exact match accepted invalid base64 prefix: got %d, want -1", got)
		}
	})

	t.Run("bounded_memory_exact_and_early_stop_both_sides", func(t *testing.T) {
		const size = 4 << 20
		big := parityRand(701, size)
		bigMock := recordedAs("big-4m", big)
		small := parityRand(702, 128)
		smallMock := recordedAs("small-128b", small)
		var chunks [][]byte
		for off := 0; off < len(big); off += pUtil.ReadChunkSize {
			chunks = append(chunks, big[off:min(off+pUtil.ReadChunkSize, len(big))])
		}

		// 1. findExactMatch on 4 MiB binary mock (both exact=false and exact=true)
		// must stream without allocating full 4 MiB decoded/joined/encoded copies.
		for _, exact := range []bool{false, true} {
			runtime.GC()
			var m0, m1 runtime.MemStats
			runtime.ReadMemStats(&m0)
			if got := findExactMatch([]*models.Mock{bigMock}, chunks, exact); got != 0 {
				t.Fatalf("exact=%v findExactMatch(4MiB) = %d, want 0", exact, got)
			}
			runtime.ReadMemStats(&m1)
			alloc := m1.TotalAlloc - m0.TotalAlloc
			if alloc > 512<<10 {
				t.Fatalf("exact=%v findExactMatch(4MiB) allocated %d KiB, want <= 512 KiB (streaming)", exact, alloc>>10)
			}
		}

		// 2. Early-stop bounds BOTH S(live) (4 MiB live vs 128 B mock) and S(rec)
		// (128 B live vs 4 MiB mock).
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		if got := findBinaryMatch([]*models.Mock{smallMock}, chunks, 0.4); got != -1 {
			t.Fatalf("4MiB live vs 128B mock: got %d, want -1", got)
		}
		runtime.ReadMemStats(&m1)
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 1<<20 {
			t.Fatalf("4MiB live vs 128B mock allocated %d KiB, want <= 1024 KiB", alloc>>10)
		}

		runtime.GC()
		runtime.ReadMemStats(&m0)
		if got := findBinaryMatch([]*models.Mock{bigMock}, [][]byte{small}, 0.4); got != -1 {
			t.Fatalf("128B live vs 4MiB mock: got %d, want -1", got)
		}
		runtime.ReadMemStats(&m1)
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 1<<20 {
			t.Fatalf("128B live vs 4MiB mock allocated %d KiB, want <= 1024 KiB", alloc>>10)
		}
	})
}

type callbackHolder struct {
	onHold func() func()
}

func (c *callbackHolder) Hold() func() { return c.onHold() }

type roundSplitStore struct {
	integrations.MockMemDb
	unheld eofStore
	held   eofStore
}

func (r *roundSplitStore) GetSessionMocks() ([]*models.Mock, error) {
	return r.unheld.GetSessionMocks()
}
func (r *roundSplitStore) GetFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (r *roundSplitStore) GetUnFilteredMocks() ([]*models.Mock, error) {
	return r.unheld.GetSessionMocks()
}
func (r *roundSplitStore) UpdateUnFilteredMock(old, newM *models.Mock) bool {
	return r.unheld.UpdateUnFilteredMock(old, newM)
}
func (r *roundSplitStore) MarkCallRound() integrations.CallRound {
	return integrations.NewCallRound(1, nil)
}
func (r *roundSplitStore) FindStagedNotOwned(models.Kind, integrations.CallRound, func(*models.Mock) bool) (string, bool) {
	return "", false
}
func (r *roundSplitStore) HoldToRound(integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return r.held, func() bool { return false }
}
