package manager

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

func makeDigestMock(name string, payloadBytes int, seed byte, reqTime time.Time) (*models.Mock, [32]byte) {
	buf := make([]byte, payloadBytes)
	for i := range buf {
		buf[i] = byte((int(seed) + i*31) & 0x7f)
	}
	sum := sha256.Sum256(buf)
	mk := &models.Mock{
		Kind: models.GENERIC,
		Name: name,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: reqTime,
			GenericRequests: []models.Payload{{
				Message: []models.OutputBinary{{Data: string(buf)}},
			}},
		},
	}
	return mk, sum
}

func mockPayloadSHA256(mk *models.Mock) [32]byte {
	if mk == nil || len(mk.Spec.GenericRequests) == 0 || len(mk.Spec.GenericRequests[0].Message) == 0 {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(mk.Spec.GenericRequests[0].Message[0].Data))
}

type outcomeSpillFactory struct {
	ramLimit    int64
	declinePut  bool
	onPutMock   func(mock *models.Mock)
	putAttempts atomic.Int64
	puts        atomic.Int64
}

func (f *outcomeSpillFactory) RAMLimit() int64 { return f.ramLimit }

func (f *outcomeSpillFactory) NewLane() OutQueueSpillLane {
	return &outcomeSpillLane{factory: f}
}

type outcomeSpillLane struct {
	factory *outcomeSpillFactory
	items   []fakeSpillItem
	closed  bool
}

func (l *outcomeSpillLane) Put(mock *models.Mock, owner string, size int64) bool {
	l.factory.putAttempts.Add(1)
	if l.factory.onPutMock != nil {
		l.factory.onPutMock(mock)
	}
	if l.closed || l.factory.declinePut {
		return false
	}
	l.items = append(l.items, fakeSpillItem{mock: mock, owner: owner, size: size})
	l.factory.puts.Add(1)
	return true
}

func (l *outcomeSpillLane) Len() int { return len(l.items) }

func (l *outcomeSpillLane) Peek() (*models.Mock, string, int64, error) {
	if len(l.items) == 0 {
		return nil, "", 0, nil
	}
	it := l.items[0]
	return it.mock, it.owner, it.size, nil
}

func (l *outcomeSpillLane) Pop() {
	if len(l.items) == 0 {
		return
	}
	l.items[0] = fakeSpillItem{}
	l.items = l.items[1:]
}

func (l *outcomeSpillLane) Detach() OutQueueSpillLane {
	if len(l.items) == 0 {
		l.closed = true
		return nil
	}
	d := &outcomeSpillLane{factory: l.factory, items: l.items}
	l.items = nil
	l.closed = true
	return d
}

func (l *outcomeSpillLane) Discard() int {
	n := len(l.items)
	l.items = nil
	l.closed = true
	return n
}

// gobDiskSpillFactory is a real on-disk gob-serializing OutQueueSpill shaped
// like the enterprise capturespill adapter so tests verify real serialization,
// FIFO, digests, and latency.
type gobDiskSpillFactory struct {
	dir         string
	ramLimit    int64
	seq         atomic.Int64
	putAttempts atomic.Int64
	puts        atomic.Int64
}

type gobDiskSpillRecord struct {
	Mock  *models.Mock
	Owner string
	Size  int64
}

func (f *gobDiskSpillFactory) RAMLimit() int64 { return f.ramLimit }

func (f *gobDiskSpillFactory) NewLane() OutQueueSpillLane {
	id := f.seq.Add(1)
	return &gobDiskSpillLane{
		factory: f,
		path:    filepath.Join(f.dir, fmt.Sprintf("lane-%d.gob", id)),
	}
}

type gobDiskSpillLane struct {
	factory *gobDiskSpillFactory
	path    string
	f       *os.File
	rOff    int64
	wOff    int64
	n       int
	closed  bool
}

func (l *gobDiskSpillLane) Put(mock *models.Mock, owner string, size int64) bool {
	l.factory.putAttempts.Add(1)
	if l.closed {
		return false
	}
	if l.f == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			return false
		}
		l.f = f
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(gobDiskSpillRecord{Mock: mock, Owner: owner, Size: size}); err != nil {
		return false
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(buf.Len()))
	if _, err := l.f.WriteAt(hdr[:], l.wOff); err != nil {
		return false
	}
	if _, err := l.f.WriteAt(buf.Bytes(), l.wOff+4); err != nil {
		return false
	}
	l.wOff += int64(4 + buf.Len())
	l.n++
	l.factory.puts.Add(1)
	return true
}

func (l *gobDiskSpillLane) Len() int { return l.n }

func (l *gobDiskSpillLane) Peek() (*models.Mock, string, int64, error) {
	if l.n == 0 || l.f == nil {
		return nil, "", 0, nil
	}
	var hdr [4]byte
	if _, err := l.f.ReadAt(hdr[:], l.rOff); err != nil {
		return nil, "", 0, err
	}
	recLen := int64(binary.LittleEndian.Uint32(hdr[:]))
	raw := make([]byte, recLen)
	if _, err := l.f.ReadAt(raw, l.rOff+4); err != nil {
		return nil, "", 0, err
	}
	var rec gobDiskSpillRecord
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&rec); err != nil {
		return nil, "", 0, err
	}
	return rec.Mock, rec.Owner, rec.Size, nil
}

func (l *gobDiskSpillLane) Pop() {
	if l.n == 0 || l.f == nil {
		return
	}
	var hdr [4]byte
	if _, err := l.f.ReadAt(hdr[:], l.rOff); err == nil {
		l.rOff += 4 + int64(binary.LittleEndian.Uint32(hdr[:]))
	}
	l.n--
	if l.n == 0 {
		l.rOff, l.wOff = 0, 0
		_ = l.f.Truncate(0)
	}
}

func (l *gobDiskSpillLane) Detach() OutQueueSpillLane {
	if l.n == 0 {
		l.Discard()
		return nil
	}
	d := &gobDiskSpillLane{
		factory: l.factory,
		path:    l.path,
		f:       l.f,
		rOff:    l.rOff,
		wOff:    l.wOff,
		n:       l.n,
	}
	l.f = nil
	l.rOff, l.wOff, l.n = 0, 0, 0
	l.closed = true
	return d
}

func (l *gobDiskSpillLane) Discard() int {
	n := l.n
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	if l.path != "" {
		_ = os.Remove(l.path)
	}
	l.rOff, l.wOff, l.n = 0, 0, 0
	l.closed = true
	return n
}

// TestOutQueue_OversizedFirstMockGiveUpWindowAllModes reproduces the
// empty-lane, !inHand window while the drainer is busy inside giveUpOutQueue's
// OnDrop callback and verifies that an oversized first mock (> outQueueMaxBytes)
// followed by 50 small mocks experiences 0/50 drops, stays under 1 MiB of
// processOutQueued delta, preserves exact FIFO order and SHA-256 digests, and
// returns quickly in ALL FOUR modes: spill_off, spill_declined, spill_fake,
// and spill_gob_disk.
func TestOutQueue_OversizedFirstMockGiveUpWindowAllModes(t *testing.T) {
	SetDefaultOutQueueSpill(nil)

	const oversizedPayload = 65 << 20 // > 64 MiB outQueueMaxBytes
	const smallCount = 50
	const ramLimit = int64(8 << 20)

	modes := []struct {
		name  string
		setup func(t *testing.T) (OutQueueSpill, func() int64)
	}{
		{
			name: "spill_off",
			setup: func(*testing.T) (OutQueueSpill, func() int64) {
				return nil, func() int64 { return 0 }
			},
		},
		{
			name: "spill_declined",
			setup: func(*testing.T) (OutQueueSpill, func() int64) {
				f := &outcomeSpillFactory{ramLimit: ramLimit, declinePut: true}
				return f, f.putAttempts.Load
			},
		},
		{
			name: "spill_fake",
			setup: func(*testing.T) (OutQueueSpill, func() int64) {
				f := &outcomeSpillFactory{ramLimit: ramLimit}
				return f, f.putAttempts.Load
			},
		},
		{
			name: "spill_gob_disk",
			setup: func(t *testing.T) (OutQueueSpill, func() int64) {
				f := &gobDiskSpillFactory{dir: t.TempDir(), ramLimit: ramLimit}
				return f, f.putAttempts.Load
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			base := processOutQueued.Load()
			ch := make(chan *models.Mock, 1)
			ch <- &models.Mock{Name: "filler"}
			clk := &stall.ManualClock{}
			mgr := New(zap.NewNop())
			mgr.outClock, mgr.outStall = clk, time.Hour
			mgr.SetOutputChannel(ch)
			spill, putAttempts := tc.setup(t)
			mgr.SetOutQueueSpill(spill)
			registerSpillCleanup(t, mgr, ch, base, nil)

			now := time.Now().Add(-time.Minute)
			huge, hugeSum := makeDigestMock("huge-first", oversizedPayload, 7, now.Add(time.Second))
			if sz := mockSize(huge); sz <= outQueueMaxBytes {
				t.Fatalf("setup: mockSize(huge) = %d, want > outQueueMaxBytes (%d)", sz, outQueueMaxBytes)
			}
			wantSums := make(map[string][32]byte, smallCount+1)
			wantSums[huge.Name] = hugeSum
			smallMocks := make([]*models.Mock, smallCount)
			for i := 0; i < smallCount; i++ {
				sm, sum := makeDigestMock(fmt.Sprintf("small-%02d", i), 4096, byte(17+i), now.Add(time.Second+time.Duration(i+1)*time.Millisecond))
				smallMocks[i] = sm
				wantSums[sm.Name] = sum
			}

			var burstOnce sync.Once
			burstDone := make(chan struct{})
			var burstDrops atomic.Int64
			var peakDelta atomic.Int64
			var delivered atomic.Int64
			var hugeRes MockDrop
			var hugePutAttempts int64

			mgr.OnDrop(func(mk *models.Mock) {
				if mk.Name != "seed-stall" {
					return
				}
				burstOnce.Do(func() {
					defer close(burstDone)
					hugeRes = mgr.send(huge, "", func(ok bool) {
						if ok {
							delivered.Add(1)
						}
					})
					hugePutAttempts = putAttempts()
					if d := processOutQueued.Load() - base; d > peakDelta.Load() {
						peakDelta.Store(d)
					}
					for i, sm := range smallMocks {
						res := mgr.send(sm, fmt.Sprintf("tc-%02d", i), func(ok bool) {
							if ok {
								delivered.Add(1)
							}
						})
						if res != MockTaken {
							burstDrops.Add(1)
						}
						if d := processOutQueued.Load() - base; d > peakDelta.Load() {
							peakDelta.Store(d)
						}
					}
				})
			})

			// Seed one mock and trip the stall clock so giveUpOutQueue invokes
			// OnDrop while lane.queue is empty and lane.inHand is false.
			seed := makeSizedMock("seed-stall", 1024, now)
			if res := mgr.send(seed, "", nil); res != MockTaken {
				t.Fatalf("seed send = %v, want MockTaken", res)
			}
			waitClockPending(t, clk)
			clk.Advance(2 * time.Hour)

			select {
			case <-burstDone:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for giveUpOutQueue burst window")
			}

			if hugeRes != MockTaken {
				t.Fatalf("oversized first mock result = %v, want MockTaken", hugeRes)
			}
			if got := burstDrops.Load(); got != 0 {
				t.Fatalf("[%s] dropped %d/%d mocks behind oversized first mock (peak processOutQueued delta=%d)",
					tc.name, got, smallCount, peakDelta.Load())
			}
			if pk := peakDelta.Load(); pk >= 1<<20 {
				t.Fatalf("[%s] peak processOutQueued delta = %d, want < 1 MiB (lone mock must not be charged)", tc.name, pk)
			}
			// Lone mock stays in RAM head without attempting a spill round-trip.
			if hugePutAttempts != 0 {
				t.Fatalf("[%s] huge first send attempted %d spill puts, want 0", tc.name, hugePutAttempts)
			}

			// Unblock channel and verify exact FIFO + SHA-256 digests.
			<-ch // filler
			total := smallCount + 1
			for i := 0; i < total; i++ {
				select {
				case got := <-ch:
					wantName := "huge-first"
					if i > 0 {
						wantName = fmt.Sprintf("small-%02d", i-1)
					}
					if got.Name != wantName {
						t.Fatalf("[%s] delivery[%d] = %q, want %q (FIFO violated)", tc.name, i, got.Name, wantName)
					}
					if gotSum := mockPayloadSHA256(got); gotSum != wantSums[wantName] {
						t.Fatalf("[%s] delivery[%d] (%s) SHA-256 mismatch", tc.name, i, wantName)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("[%s] timed out draining mock %d/%d", tc.name, i, total)
				}
			}
			waitOutQueue(t, mgr)
			if got := delivered.Load(); got != int64(total) {
				t.Fatalf("[%s] delivered callbacks = %d, want %d", tc.name, got, total)
			}
			mgr.CloseOutChan()
			if delta := processOutQueued.Load() - base; delta != 0 {
				t.Fatalf("[%s] processOutQueued leaked %d bytes after drain", tc.name, delta)
			}
		})
	}
}

// TestOutQueue_OversizedMockOrderingsAndBackToBack checks oversized mocks at
// first/middle/last and two oversized mocks back-to-back with real gob-on-disk
// spill (0 drops, exact FIFO & SHA-256) and spill-off back-to-back (second
// oversized mock counted-dropped fail-closed so RAM stays bounded at one
// oversized mock per lane).
func TestOutQueue_OversizedMockOrderingsAndBackToBack(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	const oversizedPayload = 65 << 20
	const ramLimit = int64(8 << 20)

	t.Run("spill_gob_disk_orderings", func(t *testing.T) {
		for _, pos := range []string{"first", "middle", "last", "two_back_to_back"} {
			t.Run(pos, func(t *testing.T) {
				base := processOutQueued.Load()
				ch := make(chan *models.Mock, 1)
				ch <- &models.Mock{Name: "filler"}
				mgr := New(zap.NewNop())
				mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
				mgr.SetOutputChannel(ch)
				mgr.SetOutQueueSpill(&gobDiskSpillFactory{dir: t.TempDir(), ramLimit: ramLimit})
				registerSpillCleanup(t, mgr, ch, base, nil)

				now := time.Now().Add(-time.Minute)
				type item struct {
					mk  *models.Mock
					sum [32]byte
				}
				var seq []item
				addSmall := func(i int) {
					mk, sum := makeDigestMock(fmt.Sprintf("small-%02d", i), 4096, byte(3+i), now.Add(time.Duration(len(seq))*time.Millisecond))
					seq = append(seq, item{mk: mk, sum: sum})
				}
				addHuge := func(tag string, seed byte) {
					mk, sum := makeDigestMock(tag, oversizedPayload, seed, now.Add(time.Duration(len(seq))*time.Millisecond))
					seq = append(seq, item{mk: mk, sum: sum})
				}
				switch pos {
				case "first":
					addHuge("huge-0", 11)
					for i := 0; i < 10; i++ {
						addSmall(i)
					}
				case "middle":
					for i := 0; i < 5; i++ {
						addSmall(i)
					}
					addHuge("huge-0", 12)
					for i := 5; i < 10; i++ {
						addSmall(i)
					}
				case "last":
					for i := 0; i < 10; i++ {
						addSmall(i)
					}
					addHuge("huge-0", 13)
				case "two_back_to_back":
					addHuge("huge-0", 14)
					addHuge("huge-1", 15)
					for i := 0; i < 5; i++ {
						addSmall(i)
					}
				}

				for _, it := range seq {
					if res := mgr.send(it.mk, "", nil); res != MockTaken {
						t.Fatalf("[%s] send(%s) = %v, want MockTaken", pos, it.mk.Name, res)
					}
				}

				<-ch // filler
				for i, want := range seq {
					select {
					case got := <-ch:
						if got.Name != want.mk.Name {
							t.Fatalf("[%s] delivery[%d] = %q, want %q", pos, i, got.Name, want.mk.Name)
						}
						if gotSum := mockPayloadSHA256(got); gotSum != want.sum {
							t.Fatalf("[%s] delivery[%d] (%s) SHA-256 mismatch", pos, i, want.mk.Name)
						}
					case <-time.After(15 * time.Second):
						t.Fatalf("[%s] timed out draining %d/%d", pos, i, len(seq))
					}
				}
				waitOutQueue(t, mgr)
				mgr.CloseOutChan()
				if delta := processOutQueued.Load() - base; delta != 0 {
					t.Fatalf("[%s] processOutQueued leaked %d bytes", pos, delta)
				}
			})
		}
	})

	t.Run("spill_off_two_oversized_second_drops_fail_closed", func(t *testing.T) {
		base := processOutQueued.Load()
		ch := make(chan *models.Mock, 1)
		ch <- &models.Mock{Name: "filler"}
		mgr := New(zap.NewNop())
		mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
		mgr.SetOutputChannel(ch)
		mgr.SetOutQueueSpill(nil)
		registerSpillCleanup(t, mgr, ch, base, nil)

		var onDropped atomic.Int64
		mgr.OnDrop(func(*models.Mock) { onDropped.Add(1) })

		now := time.Now().Add(-time.Minute)
		h1, sum1 := makeDigestMock("huge-1", oversizedPayload, 21, now)
		h2, _ := makeDigestMock("huge-2", oversizedPayload, 22, now.Add(time.Millisecond))

		var h2DoneOk atomic.Bool
		var h2DoneCalled atomic.Bool
		if res := mgr.send(h1, "", nil); res != MockTaken {
			t.Fatalf("huge-1 = %v, want MockTaken", res)
		}
		waitSpillFirstInHand(t, mgr)
		if res := mgr.send(h2, "tc-h2", func(ok bool) {
			h2DoneOk.Store(ok)
			h2DoneCalled.Store(true)
		}); res != MockDroppedOutputFull {
			t.Fatalf("huge-2 behind huge-1 with spill off = %v, want MockDroppedOutputFull (RAM must stay bounded)", res)
		}
		if !h2DoneCalled.Load() || h2DoneOk.Load() {
			t.Fatalf("huge-2 done callback: called=%v ok=%v, want true/false", h2DoneCalled.Load(), h2DoneOk.Load())
		}
		if onDropped.Load() != 1 {
			t.Fatalf("OnDrop count = %d, want 1", onDropped.Load())
		}
		if !mgr.WasMockDroppedForTC("tc-h2") {
			t.Fatal("expected WasMockDroppedForTC(tc-h2) == true for counted drop")
		}

		<-ch // filler
		select {
		case got := <-ch:
			if got.Name != "huge-1" || mockPayloadSHA256(got) != sum1 {
				t.Fatalf("delivered %q with wrong digest", got.Name)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for huge-1")
		}
		waitOutQueue(t, mgr)
		mgr.CloseOutChan()
		if delta := processOutQueued.Load() - base; delta != 0 {
			t.Fatalf("processOutQueued leaked %d bytes", delta)
		}
	})
}

// TestOutQueue_SpillDeclinedAfterLaneEmptiesAdmitsUncharged exercises the
// spill-declined fallback path where a prior in-hand mock drains completely
// while spill.Put is running and Put then declines: the oversized mock becomes
// the lone next in-hand mock, is admitted uncharged (0 bytes), and concurrent
// sends behind it see 0 drops.
func TestOutQueue_SpillDeclinedAfterLaneEmptiesAdmitsUncharged(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	base := processOutQueued.Load()
	ch := make(chan *models.Mock, 1)
	ch <- &models.Mock{Name: "filler"}
	mgr := New(zap.NewNop())
	mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
	mgr.SetOutputChannel(ch)

	const oversizedPayload = 65 << 20
	const smallCount = 20

	inPut := make(chan struct{})
	releasePut := make(chan struct{})
	var putOnce sync.Once
	var relOnce sync.Once
	unlockPut := func() { relOnce.Do(func() { close(releasePut) }) }
	t.Cleanup(unlockPut)

	spill := &outcomeSpillFactory{
		ramLimit:   8 << 20,
		declinePut: true,
		onPutMock: func(mk *models.Mock) {
			if mk.Name == "huge-declined" {
				putOnce.Do(func() {
					close(inPut)
					<-releasePut
				})
			}
		},
	}
	mgr.SetOutQueueSpill(spill)
	registerSpillCleanup(t, mgr, ch, base, nil)

	now := time.Now().Add(-time.Minute)
	prior := makeSizedMock("prior-inhand", 1024, now)
	if res := mgr.send(prior, "", nil); res != MockTaken {
		t.Fatalf("prior send = %v, want MockTaken", res)
	}
	// Wait until prior is inHand so huge-declined takes the overRAM -> spill.Put path.
	dl := time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) {
		mgr.outQueueMu.Lock()
		ih := mgr.out != nil && mgr.out.inHand
		mgr.outQueueMu.Unlock()
		if ih {
			break
		}
		time.Sleep(time.Millisecond)
	}

	huge, hugeSum := makeDigestMock("huge-declined", oversizedPayload, 33, now.Add(time.Millisecond))
	hugeResCh := make(chan MockDrop, 1)
	go func() {
		hugeResCh <- mgr.send(huge, "", nil)
	}()

	select {
	case <-inPut:
	case <-time.After(5 * time.Second):
		unlockPut()
		t.Fatal("huge-declined did not enter spill.Put")
	}

	// Drain filler + prior-inhand while huge-declined is inside spill.Put, then
	// refill ch with a blocker so huge-declined cannot fast-path into ch and
	// hits the empty-lane spill-declined RAM fallback.
	<-ch // filler
	gotPrior := <-ch
	if gotPrior.Name != "prior-inhand" {
		unlockPut()
		t.Fatalf("expected prior-inhand, got %q", gotPrior.Name)
	}
	dl = time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) {
		mgr.outQueueMu.Lock()
		empty := mgr.out != nil && !mgr.out.inHand && len(mgr.out.queue) == 0
		mgr.outQueueMu.Unlock()
		if empty {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ch <- &models.Mock{Name: "blocker"}

	unlockPut()
	if res := <-hugeResCh; res != MockTaken {
		t.Fatalf("huge-declined after lane emptied = %v, want MockTaken", res)
	}
	if d := processOutQueued.Load() - base; d >= 1<<20 {
		t.Fatalf("processOutQueued delta after empty-lane spill decline = %d, want < 1 MiB", d)
	}

	// Subsequent small sends must not drop behind huge-declined.
	for i := 0; i < smallCount; i++ {
		sm := makeSizedMock(fmt.Sprintf("post-%02d", i), 4096, now.Add(time.Duration(i+2)*time.Millisecond))
		if res := mgr.send(sm, "", nil); res != MockTaken {
			t.Fatalf("post-%02d = %v, want MockTaken", i, res)
		}
	}

	<-ch // blocker
	gotHuge := <-ch
	if gotHuge.Name != "huge-declined" || mockPayloadSHA256(gotHuge) != hugeSum {
		t.Fatalf("got %q with digest mismatch", gotHuge.Name)
	}
	for i := 0; i < smallCount; i++ {
		got := <-ch
		if got.Name != fmt.Sprintf("post-%02d", i) {
			t.Fatalf("post[%d] = %q, want post-%02d", i, got.Name, i)
		}
	}
	waitOutQueue(t, mgr)
	mgr.CloseOutChan()
	if delta := processOutQueued.Load() - base; delta != 0 {
		t.Fatalf("processOutQueued leaked %d bytes", delta)
	}
}

// TestOutQueue_GiveUpUnchargedLoneMockZeroAccountingDrift verifies that if a
// consumer stalls while a lone uncharged oversized mock and charged mocks
// behind it sit in lane.queue, giveUpOutQueue refunds the exact charged bytes
// with zero drift.
func TestOutQueue_GiveUpUnchargedLoneMockZeroAccountingDrift(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	base := processOutQueued.Load()
	ch := make(chan *models.Mock, 1)
	ch <- &models.Mock{Name: "filler"}
	clk := &stall.ManualClock{}
	mgr := New(zap.NewNop())
	mgr.outClock, mgr.outStall = clk, time.Hour
	mgr.SetOutputChannel(ch)
	mgr.SetOutQueueSpill(nil)
	registerSpillCleanup(t, mgr, ch, base, nil)

	now := time.Now().Add(-time.Minute)
	huge, _ := makeDigestMock("huge-stall", 65<<20, 41, now)
	if res := mgr.send(huge, "", nil); res != MockTaken {
		t.Fatalf("huge-stall = %v, want MockTaken", res)
	}
	for i := 0; i < 5; i++ {
		sm := makeSizedMock(fmt.Sprintf("tail-%02d", i), 4096, now.Add(time.Duration(i+1)*time.Millisecond))
		if res := mgr.send(sm, "", nil); res != MockTaken {
			t.Fatalf("tail-%02d = %v, want MockTaken", i, res)
		}
	}
	waitClockPending(t, clk)
	clk.Advance(2 * time.Hour)
	waitOutQueue(t, mgr)
	<-ch // filler
	mgr.CloseOutChan()
	if delta := processOutQueued.Load() - base; delta != 0 {
		t.Fatalf("processOutQueued drifted by %d bytes after giveUpOutQueue", delta)
	}
}

func assertOutQueueLaneCharges(t *testing.T, mgr *SyncMockManager, tag string) (int, int64) {
	t.Helper()
	mgr.outQueueMu.Lock()
	defer mgr.outQueueMu.Unlock()
	lane := mgr.out
	zero := 0
	var qs, ts int64
	for i, q := range lane.queue {
		qs += q.size
		realSz := mockSize(q.mock)
		if q.size == 0 && realSz > 0 {
			zero++
			if i != 0 {
				t.Errorf("%s: 0-charged entry at queue[%d] (not the head)", tag, i)
			}
			if lane.inHand {
				t.Errorf("%s: 0-charged entry queued while drainer holds a mock in hand", tag)
			}
		} else if q.size != realSz {
			t.Errorf("%s: queue[%d] charged %d, mockSize %d", tag, i, q.size, realSz)
		}
	}
	for i, q := range lane.tail {
		ts += q.size
		realSz := mockSize(q.mock)
		if q.size != realSz {
			t.Errorf("%s: tail[%d] charged %d, mockSize %d", tag, i, q.size, realSz)
		}
	}
	if qs != lane.bytes || ts != lane.tailBytes {
		t.Errorf("%s: lane.bytes=%d sum=%d tailBytes=%d sum=%d", tag, lane.bytes, qs, lane.tailBytes, ts)
	}
	if zero > 1 {
		t.Errorf("%s: %d 0-charged entries", tag, zero)
	}
	return zero, qs + ts
}

func waitOutQueueLaneQuiet(t *testing.T, mgr *SyncMockManager) {
	t.Helper()
	dl := time.Now().Add(20 * time.Second)
	for time.Now().Before(dl) {
		mgr.outQueueMu.Lock()
		l := mgr.out
		q := l.inHand && l.spillInFlight == 0
		if !l.draining {
			q = true
		}
		mgr.outQueueMu.Unlock()
		if q {
			time.Sleep(2 * time.Millisecond)
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("lane never went quiet")
}

func laneSpillMetaBytes(mgr *SyncMockManager) int64 {
	l := mgr.out
	l.spillMu.Lock()
	defer l.spillMu.Unlock()
	return l.spillMetaBytes
}

// TestOutQueue_DeclinedSpillNonEmptyLaneBoundsAndCharges verifies the
// spill-declined RAM fallback when the lane is NOT empty (a mock is in hand):
// a mock over the bound is fail-closed dropped (counted, OnDrop, done(false),
// WasMockDroppedForTC), and a mock over ramLimit but under the bound is
// admitted and charged its full mockSize with zero drift after close.
func TestOutQueue_DeclinedSpillNonEmptyLaneBoundsAndCharges(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	base := processOutQueued.Load()
	ch := make(chan *models.Mock, 1)
	ch <- &models.Mock{Name: "filler"}
	mgr := New(zap.NewNop())
	mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
	mgr.SetOutputChannel(ch)

	const ramLimit = int64(8 << 20)
	spill := &outcomeSpillFactory{ramLimit: ramLimit, declinePut: true}
	mgr.SetOutQueueSpill(spill)
	registerSpillCleanup(t, mgr, ch, base, nil)

	var onDrop atomic.Int64
	mgr.OnDrop(func(*models.Mock) { onDrop.Add(1) })

	now := time.Now().Add(-time.Minute)
	prior := makeSizedMock("prior-inhand", 1024, now)
	if res := mgr.send(prior, "", nil); res != MockTaken {
		t.Fatalf("prior = %v, want MockTaken", res)
	}
	waitSpillFirstInHand(t, mgr)

	// 1) Over bound + over ramLimit with declined spill on a non-empty lane:
	// must fail closed with MockDroppedOutputFull and full drop accounting.
	overBound, _ := makeDigestMock("declined-over-bound", 65<<20, 51, now.Add(time.Millisecond))
	var overDoneCalled, overDoneOk atomic.Bool
	if res := mgr.send(overBound, "tc-over", func(ok bool) {
		overDoneOk.Store(ok)
		overDoneCalled.Store(true)
	}); res != MockDroppedOutputFull {
		t.Fatalf("over-bound declined send = %v, want MockDroppedOutputFull", res)
	}
	if spill.putAttempts.Load() < 1 {
		t.Fatalf("expected over-bound mock to attempt spill.Put, got %d attempts", spill.putAttempts.Load())
	}
	if !overDoneCalled.Load() || overDoneOk.Load() {
		t.Fatalf("over-bound done callback: called=%v ok=%v, want true/false", overDoneCalled.Load(), overDoneOk.Load())
	}
	if onDrop.Load() != 1 {
		t.Fatalf("OnDrop count = %d, want 1", onDrop.Load())
	}
	if !mgr.WasMockDroppedForTC("tc-over") {
		t.Fatal("expected WasMockDroppedForTC(tc-over) == true")
	}
	if d := processOutQueued.Load() - base; d != 0 {
		t.Fatalf("processOutQueued delta after dropped over-bound = %d, want 0", d)
	}

	// 2) Over ramLimit but under bound with declined spill on a non-empty lane:
	// must be admitted into RAM and charged its full mockSize.
	underBound, underSum := makeDigestMock("declined-under-bound", 12<<20, 52, now.Add(2*time.Millisecond))
	wantSize := mockSize(underBound)
	prevAttempts := spill.putAttempts.Load()
	if res := mgr.send(underBound, "tc-under", nil); res != MockTaken {
		t.Fatalf("under-bound declined send = %v, want MockTaken", res)
	}
	if spill.putAttempts.Load() <= prevAttempts {
		t.Fatalf("expected under-bound mock (> ramLimit) to attempt spill.Put")
	}
	if zero, charged := assertOutQueueLaneCharges(t, mgr, "declined-nonempty"); zero != 0 || charged != wantSize {
		t.Fatalf("lane charges: zero=%d charged=%d, want 0 and %d", zero, charged, wantSize)
	}
	if d := processOutQueued.Load() - base; d != wantSize {
		t.Fatalf("processOutQueued delta = %d, want exact mockSize %d", d, wantSize)
	}

	// Drain and confirm FIFO, digest, and zero accounting drift.
	<-ch // filler
	if got := <-ch; got.Name != "prior-inhand" {
		t.Fatalf("first delivered = %q, want prior-inhand", got.Name)
	}
	if got := <-ch; got.Name != "declined-under-bound" || mockPayloadSHA256(got) != underSum {
		t.Fatalf("second delivered = %q with wrong digest", got.Name)
	}
	waitOutQueue(t, mgr)
	mgr.CloseOutChan()
	if d := processOutQueued.Load() - base; d != 0 {
		t.Fatalf("processOutQueued drifted by %d bytes after close", d)
	}
}

// TestOutQueue_InHandMockChargesNextQueuedMock verifies that while a drainer
// holds a mock in hand (lane.inHand == true, len(lane.queue) == 0), the next
// queued mock is charged its full mockSize (never treated as a lone 0-charged
// mock).
func TestOutQueue_InHandMockChargesNextQueuedMock(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	base := processOutQueued.Load()
	ch := make(chan *models.Mock, 1)
	ch <- &models.Mock{Name: "filler"}
	mgr := New(zap.NewNop())
	mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
	mgr.SetOutputChannel(ch)
	mgr.SetOutQueueSpill(nil)
	registerSpillCleanup(t, mgr, ch, base, nil)

	now := time.Now().Add(-time.Minute)
	if res := mgr.send(makeSizedMock("inhand-first", 1024, now), "", nil); res != MockTaken {
		t.Fatalf("first = %v, want MockTaken", res)
	}
	waitSpillFirstInHand(t, mgr)

	second := makeSizedMock("queued-second", 1<<20, now.Add(time.Millisecond))
	wantSize := mockSize(second)
	if res := mgr.send(second, "", nil); res != MockTaken {
		t.Fatalf("second = %v, want MockTaken", res)
	}
	if zero, charged := assertOutQueueLaneCharges(t, mgr, "inhand-next"); zero != 0 || charged != wantSize {
		t.Fatalf("lane charges: zero=%d charged=%d, want 0 and %d", zero, charged, wantSize)
	}
	if d := processOutQueued.Load() - base; d != wantSize {
		t.Fatalf("processOutQueued delta = %d, want %d", d, wantSize)
	}

	<-ch // filler
	if got := <-ch; got.Name != "inhand-first" {
		t.Fatalf("got %q, want inhand-first", got.Name)
	}
	if got := <-ch; got.Name != "queued-second" {
		t.Fatalf("got %q, want queued-second", got.Name)
	}
	waitOutQueue(t, mgr)
	mgr.CloseOutChan()
	if d := processOutQueued.Load() - base; d != 0 {
		t.Fatalf("processOutQueued drifted by %d bytes after close", d)
	}
}

// TestOutQueue_LonePredicateRace fires 32 concurrent sends onto an empty lane
// with a stalled consumer across spill_off, spill_fake, and spill_declined,
// asserting that at most one mock is uncharged, once the drainer holds it no
// 0-charged entry remains in queue or tail, processOutQueued matches exact
// charged+meta within the bound, and close leaves zero drift.
func TestOutQueue_LonePredicateRace(t *testing.T) {
	SetDefaultOutQueueSpill(nil)
	const rounds = 25
	const k = 32
	for _, mode := range []string{"spill_off", "spill_fake", "spill_declined"} {
		t.Run(mode, func(t *testing.T) {
			for r := 0; r < rounds; r++ {
				base := processOutQueued.Load()
				ch := make(chan *models.Mock, 1)
				ch <- &models.Mock{Name: "filler"}
				mgr := New(zap.NewNop())
				mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
				mgr.SetOutputChannel(ch)
				switch mode {
				case "spill_fake":
					mgr.SetOutQueueSpill(&outcomeSpillFactory{ramLimit: 8 << 20})
				case "spill_declined":
					mgr.SetOutQueueSpill(&outcomeSpillFactory{
						ramLimit:   8 << 20,
						declinePut: true,
						onPutMock:  func(*models.Mock) { runtime.Gosched() },
					})
				}
				mks := make([]*models.Mock, k)
				now := time.Now()
				for i := range mks {
					mks[i] = makeSizedMock(fmt.Sprintf("r%03d-%02d", r, i), (2<<20)+i*1024, now)
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := 0; i < k; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						<-start
						mgr.send(mks[i], fmt.Sprintf("tc-%02d", i), nil)
					}(i)
				}
				close(start)
				wg.Wait()
				waitOutQueueLaneQuiet(t, mgr)
				zero, charged := assertOutQueueLaneCharges(t, mgr, fmt.Sprintf("%s r%d", mode, r))
				if zero != 0 {
					t.Fatalf("%s r%d: %d 0-charged entries left while drainer holds inHand", mode, r, zero)
				}
				meta := laneSpillMetaBytes(mgr)
				delta := processOutQueued.Load() - base
				if delta != charged+meta {
					t.Fatalf("%s r%d: processOutQueued delta=%d, lane charged=%d + meta=%d", mode, r, delta, charged, meta)
				}
				if delta > outQueueMaxBytes-outQueueSharedRoom {
					t.Fatalf("%s r%d: processOutQueued delta=%d past bound %d", mode, r, delta, outQueueMaxBytes-outQueueSharedRoom)
				}
				doneDrain := make(chan struct{})
				go func() {
					defer close(doneDrain)
					for range ch {
					}
				}()
				mgr.CloseOutChan()
				<-doneDrain
				if d := processOutQueued.Load() - base; d != 0 {
					t.Fatalf("%s r%d: drift %d after close", mode, r, d)
				}
			}
		})
	}
}
