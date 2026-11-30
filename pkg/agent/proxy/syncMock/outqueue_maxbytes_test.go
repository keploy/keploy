package manager

import (
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func loggedQueueBoundBytes(logs *observer.ObservedLogs) (int64, bool) {
	for _, entry := range logs.All() {
		if v, ok := entry.ContextMap()["queue_bound_bytes"]; ok {
			if n, ok := v.(int64); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func TestSetOutQueueMaxBytes_DefaultResetAndFloor(t *testing.T) {
	t.Cleanup(func() { SetOutQueueMaxBytes(0) })

	SetOutQueueMaxBytes(0)
	if got := OutQueueMaxBytes(); got != outQueueMaxBytes {
		t.Fatalf("default OutQueueMaxBytes() = %d, want %d", got, outQueueMaxBytes)
	}
	if got := outQueueSharedReserve(OutQueueMaxBytes()); got != outQueueSharedRoom {
		t.Fatalf("default outQueueSharedReserve = %d, want %d", got, outQueueSharedRoom)
	}

	// Positive values below the 64 MiB floor clamp up to 64 MiB.
	for _, below := range []int64{1, 1 << 20, outQueueMaxBytes - 1} {
		SetOutQueueMaxBytes(below)
		if got := OutQueueMaxBytes(); got != outQueueMaxBytes {
			t.Fatalf("SetOutQueueMaxBytes(%d): OutQueueMaxBytes() = %d, want floor %d", below, got, outQueueMaxBytes)
		}
	}

	// Raising above the floor takes effect.
	const raised int64 = 192 << 20
	SetOutQueueMaxBytes(raised)
	if got := OutQueueMaxBytes(); got != raised {
		t.Fatalf("SetOutQueueMaxBytes(%d): OutQueueMaxBytes() = %d, want %d", raised, got, raised)
	}

	// Zero and negative values reset to the 64 MiB default.
	for _, reset := range []int64{0, -1, -(64 << 20)} {
		SetOutQueueMaxBytes(raised)
		SetOutQueueMaxBytes(reset)
		if got := OutQueueMaxBytes(); got != outQueueMaxBytes {
			t.Fatalf("SetOutQueueMaxBytes(%d): OutQueueMaxBytes() = %d, want default %d", reset, got, outQueueMaxBytes)
		}
	}
}

func TestSetOutQueueMaxBytes_RaisedBoundQueueBoundAndSendFor(t *testing.T) {
	t.Cleanup(func() { SetOutQueueMaxBytes(0) })
	SetOutQueueMaxBytes(0)

	core, logs := observer.New(zapcore.ErrorLevel)
	m := New(zap.New(core))
	ch, _ := fullLane(t, m)

	now := time.Now()
	shared := sharedAt(t, "c1", now)
	owned := addMockTo("c1", false)
	epoch := m.revokeEpoch.Load()

	// Default 64 MiB: queueBound returns 64 MiB (shared) and 48 MiB (owned).
	if got := m.queueBound(shared, "", epoch); got != outQueueMaxBytes {
		t.Fatalf("default shared queueBound = %d, want %d", got, outQueueMaxBytes)
	}
	if got := m.queueBound(owned, "test-1", epoch); got != outQueueMaxBytes-outQueueSharedRoom {
		t.Fatalf("default owned queueBound = %d, want %d", got, outQueueMaxBytes-outQueueSharedRoom)
	}

	// Pre-load processOutQueued with 64 MiB: at default 64 MiB, a new owned mock drops.
	queueAt(t, outQueueMaxBytes)
	if got := sendNow(m, addMockTo("c1", false), "test-default-drop"); got != MockDroppedOutputFull {
		t.Fatalf("default 64 MiB bound with 64 MiB queued: send = %q, want %q", got, MockDroppedOutputFull)
	}
	if got, ok := loggedQueueBoundBytes(logs); !ok || got != outQueueMaxBytes {
		t.Fatalf("default sayDrop queue_bound_bytes = (%d, %v), want (%d, true)", got, ok, outQueueMaxBytes)
	}

	// Raise bound to 192 MiB: shared bound = 192 MiB, owned bound = 144 MiB (48 MiB shared reserve).
	const raised int64 = 192 << 20
	const wantOwned int64 = 144 << 20
	const wantReserve int64 = 48 << 20
	SetOutQueueMaxBytes(raised)
	if got := OutQueueMaxBytes(); got != raised {
		t.Fatalf("OutQueueMaxBytes() = %d, want %d", got, raised)
	}
	if got := m.queueBound(shared, "", epoch); got != raised {
		t.Fatalf("raised shared queueBound = %d, want %d", got, raised)
	}
	if got := m.queueBound(owned, "test-1", epoch); got != wantOwned {
		t.Fatalf("raised owned queueBound = %d, want %d", got, wantOwned)
	}

	// Still pre-loaded with 64 MiB: owned mock is now accepted and queued rather than dropped.
	if got := sendNow(m, addMockTo("c1", false), "test-raised-ok"); got != MockTaken {
		t.Fatalf("raised 192 MiB bound with 64 MiB queued: send = %q, want %q", got, MockTaken)
	}

	// Push queued bytes up to 144 MiB (64 MiB + 80 MiB): owned mock drops, shared mock still fits.
	queueAt(t, wantOwned-outQueueMaxBytes)
	if got := sendNow(m, addMockTo("c1", false), "test-raised-owned-drop"); got != MockDroppedOutputFull {
		t.Fatalf("raised 192 MiB bound at 144 MiB owned bound: owned send = %q, want %q", got, MockDroppedOutputFull)
	}
	if got := sendNow(m, sharedAt(t, "c1", now), ""); got != MockTaken {
		t.Fatalf("raised 192 MiB bound at 144 MiB owned bound: shared send = %q, want %q", got, MockTaken)
	}

	// Verify sayDrop reports the raised queue_bound_bytes on a fresh manager's first overflow drop.
	core2, logs2 := observer.New(zapcore.ErrorLevel)
	m2 := New(zap.New(core2))
	ch2, _ := fullLane(t, m2)
	if got := sendNow(m2, addMockTo("c2", false), "test-log-bound"); got != MockDroppedOutputFull {
		t.Fatalf("m2 owned send at 144 MiB = %q, want %q", got, MockDroppedOutputFull)
	}
	if got, ok := loggedQueueBoundBytes(logs2); !ok || got != raised {
		t.Fatalf("raised sayDrop queue_bound_bytes = (%d, %v), want (%d, true)", got, ok, raised)
	}

	// Push queued bytes to 192 MiB (144 MiB + 48 MiB): shared mock now drops at the raised bound.
	queueAt(t, wantReserve)
	if got := sendNow(m, sharedAt(t, "c1", now), ""); got != MockDroppedOutputFull {
		t.Fatalf("raised 192 MiB bound at 192 MiB queued: shared send = %q, want %q", got, MockDroppedOutputFull)
	}

	// Drain both lanes cleanly before cleanup restores processOutQueued.
	for i := 0; i < 4; i++ { // filler, in-hand, test-raised-ok, shared
		<-ch
	}
	waitOutQueue(t, m)
	for i := 0; i < 2; i++ { // filler, in-hand
		<-ch2
	}
	waitOutQueue(t, m2)
}

func TestSetOutQueueMaxBytes_SpillRAMCapScalesWithBound(t *testing.T) {
	t.Cleanup(func() {
		SetOutQueueMaxBytes(0)
		SetDefaultOutQueueSpill(nil)
	})
	SetDefaultOutQueueSpill(nil)
	SetOutQueueMaxBytes(0)

	const ramLimit int64 = 64 << 20

	// At default 64 MiB (owned bound 48 MiB), spillRAMCap clamps 64 MiB down to 36 MiB.
	defaultMax := OutQueueMaxBytes()
	if got := spillRAMCap(defaultMax-outQueueSharedReserve(defaultMax), ramLimit); got != 36<<20 {
		t.Fatalf("default spillRAMCap(48 MiB, 64 MiB) = %d, want %d", got, int64(36<<20))
	}

	// At raised 192 MiB (owned bound 144 MiB, maxHead 108 MiB), RAMLimit=64 MiB is preserved unclamped.
	const raised int64 = 192 << 20
	SetOutQueueMaxBytes(raised)
	raisedMax := OutQueueMaxBytes()
	if got := spillRAMCap(raisedMax-outQueueSharedReserve(raisedMax), ramLimit); got != ramLimit {
		t.Fatalf("raised spillRAMCap(144 MiB, 64 MiB) = %d, want %d", got, ramLimit)
	}
	// A RAMLimit above 108 MiB clamps to 108 MiB (3/4 of 144 MiB owned bound).
	if got := spillRAMCap(raisedMax-outQueueSharedReserve(raisedMax), 128<<20); got != 108<<20 {
		t.Fatalf("raised spillRAMCap(144 MiB, 128 MiB) = %d, want %d", got, int64(108<<20))
	}

	// End-to-end via sendFor: with bound=192 MiB and RAMLimit=64 MiB, queuing at 48 MiB
	// (past the old 36 MiB clamp, below the new 64 MiB ramCap) stays in RAM without spilling,
	// whereas crossing 64 MiB triggers spill Put.
	m := New(zap.NewNop())
	spill := &fakeSpillFactory{ramLimit: ramLimit}
	m.SetOutQueueSpill(spill)
	ch, _ := fullLane(t, m)

	now := time.Now().Add(-time.Second)
	queueAt(t, 48<<20)
	if got := sendNow(m, makeSizedMock("ram-head", 4096, now), "tc-ram"); got != MockTaken {
		t.Fatalf("send at 48 MiB queued = %q, want %q", got, MockTaken)
	}
	if puts := spill.puts.Load(); puts != 0 {
		t.Fatalf("send at 48 MiB spilled (%d puts) with raised 192 MiB bound and 64 MiB RAMLimit; want 0 puts", puts)
	}

	// Push past 64 MiB ramCap (48 MiB + 16 MiB = 64 MiB): next mock must spill.
	queueAt(t, 16<<20)
	if got := sendNow(m, makeSizedMock("spilled", 4096, now.Add(time.Millisecond)), "tc-spill"); got != MockTaken {
		t.Fatalf("send at 64 MiB queued = %q, want %q", got, MockTaken)
	}
	if puts := spill.puts.Load(); puts != 1 {
		t.Fatalf("send past 64 MiB RAMLimit had %d spill puts, want 1", puts)
	}

	for i := 0; i < 4; i++ { // filler, in-hand, ram-head, spilled
		<-ch
	}
	waitOutQueue(t, m)
}
