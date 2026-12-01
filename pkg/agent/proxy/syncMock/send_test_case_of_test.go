package manager

import (
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"
)

// A DaemonSet's stream may refuse a test case once asked (its upload queue
// is full): one it refused is in no recording, so no manager notes it sent.
// Noted, it would stand as the recording's first test case, and a start-up
// read lost after it, before the first test case the stream did send, would
// be read as a test's: the later test cases would be kept without it.
func TestATestCaseTheStreamRefusedIsNotTheRecordingsFirst(t *testing.T) {
	own, node := New(zap.NewNop()), New(zap.NewNop())
	fullLane(t, node)
	queueAt(t, outQueueMaxBytes)
	t0 := time.Now().Add(-time.Minute)
	mgrs := []*SyncMockManager{own, node}
	asked := 0
	if SendTestCaseOf(mgrs, "", "refused", t0, t0.Add(time.Second), func() bool { asked++; return false }) {
		t.Fatal("a test case its stream refused was reported sent")
	}
	if asked != 1 {
		t.Fatalf("the stream was asked %d times to send a test case no manager left out, want 1", asked)
	}
	for _, m := range mgrs {
		if got := fmt.Sprint(sentNames(m)); got != "[]" {
			t.Fatalf("a manager noted %s sent after its stream refused it", got)
		}
		if f := m.firstSentOf(""); f != nil {
			t.Fatalf("a manager's first test case is at %v after the only one asked was refused", *f)
		}
	}
	// A start-up read lost after the refused test case's start, before any
	// test case was sent, is one any test may need.
	if got := sendNow(node, startupAt("boot", t0.Add(2*time.Second)), ""); got != MockDroppedOutputFull {
		t.Fatalf("a start-up read at the bound: %q, want %q", got, MockDroppedOutputFull)
	}
	if SendTestCaseOf(mgrs, "", "later", t0.Add(3*time.Second), t0.Add(4*time.Second), func() bool { return true }) {
		t.Fatal("a test case after a start-up read lost before the first test case sent was sent: it is recorded without the read")
	}
}

// A test case one of its managers leaves out is never handed to its stream,
// and one the stream queued is noted sent in each manager.
func TestSendTestCaseOfAsksTheStreamOnlyForATestCaseItMaySend(t *testing.T) {
	own, node := New(zap.NewNop()), New(zap.NewNop())
	fullLane(t, node)
	queueAt(t, outQueueMaxBytes)
	t0 := time.Now().Add(-time.Minute)
	mgrs := []*SyncMockManager{own, node}
	if !SendTestCaseOf(mgrs, "", "queued", t0.Add(-2*time.Second), t0.Add(-time.Second), func() bool { return true }) {
		t.Fatal("a test case its stream queued, with no loss, was reported not sent")
	}
	for _, m := range mgrs {
		if got := fmt.Sprint(sentNames(m)); got != "[queued]" {
			t.Fatalf("a manager noted %s sent, want [queued]", got)
		}
	}
	if got := sendNow(node, sharedAt(t, "c1", t0), ""); got != MockDroppedOutputFull {
		t.Fatalf("a session's mock at the bound: %q, want %q", got, MockDroppedOutputFull)
	}
	if SendTestCaseOf(mgrs, "", "after", t0.Add(time.Second), t0.Add(2*time.Second), func() bool {
		t.Error("the stream was asked to send a test case a manager left out")
		return true
	}) {
		t.Fatal("a test case after a lost session's mock was sent")
	}
	if !SendTestCaseOf(nil, "", "none", t0, t0, nil) {
		t.Fatal("a test case with no manager and a nil send was not let through")
	}
}

// The stream is asked under every manager's lock, so no loss is checked
// between its answer and the note: a loss waits until the test case is noted
// sent, and then finds it to revoke.
func TestSendTestCaseOfAsksTheStreamUnderTheManagersLocks(t *testing.T) {
	own, node := New(zap.NewNop()), New(zap.NewNop())
	t0 := time.Now().Add(-time.Minute)
	SendTestCaseOf([]*SyncMockManager{own, node}, "", "x", t0, t0.Add(time.Second), func() bool {
		for i, m := range []*SyncMockManager{own, node} {
			if m.sharedLossMu.TryLock() {
				m.sharedLossMu.Unlock()
				t.Errorf("manager %d's lock was free while its stream was asked", i)
			}
		}
		return true
	})
}

// SendTestCaseOfDests holds every manager's lock atomically while asking the
// stream, and notes each manager under its own destination key (e.g. bare pod
// name on a per-app manager vs recording key on the node-default manager).
func TestSendTestCaseOfDestsLocksAtomicallyAndKeysPerManager(t *testing.T) {
	own, node := New(zap.NewNop()), New(zap.NewNop())
	own.SetDestinationOf(appOf, nil)
	node.SetDestinationOf(appOf, nil)
	fullLane(t, own)
	fullLane(t, node)
	queueAt(t, outQueueMaxBytes)

	t0 := time.Now().Add(-time.Minute)
	targets := []SendTestCaseDest{
		{Mgr: own, Dest: "pod-a"},
		{Mgr: nil, Dest: "ignored"},
		{Mgr: node, Dest: "rec-app-1"},
		{Mgr: own, Dest: "duplicate-ignored"},
	}

	var locksHeld bool
	if !SendTestCaseOfDests(targets, "tc-pod-a-1", t0.Add(10*time.Second), t0.Add(11*time.Second), func() bool {
		if own.sharedLossMu.TryLock() {
			own.sharedLossMu.Unlock()
			t.Error("own.sharedLossMu was unlocked during send callback")
		}
		if node.sharedLossMu.TryLock() {
			node.sharedLossMu.Unlock()
			t.Error("node.sharedLossMu was unlocked during send callback")
		}
		locksHeld = true
		return true
	}) {
		t.Fatal("SendTestCaseOfDests refused tc-pod-a-1 unexpectedly")
	}
	if !locksHeld {
		t.Fatal("send callback did not run")
	}

	if got := own.firstSentOf("pod-a"); got == nil || !got.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("own.firstSentOf(pod-a) = %v, want %v", got, t0.Add(10*time.Second))
	}
	if got := own.firstSentOf("rec-app-1"); got != nil {
		t.Fatalf("own must not record under node's key rec-app-1, got %v", *got)
	}
	if got := node.firstSentOf("rec-app-1"); got == nil || !got.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("node.firstSentOf(rec-app-1) = %v, want %v", got, t0.Add(10*time.Second))
	}
	if got := node.firstSentOf("pod-a"); got != nil {
		t.Fatalf("node must not record under own's key pod-a, got %v", *got)
	}

	// A startup mock lost for pod-b (which has sent no test case yet on own)
	// after pod-a's first test case is still a startup loss for pod-b, so
	// subsequent pod-b test cases are left out while pod-a's earlier startup
	// window is tracked independently under pod-a.
	if got := sendNow(own, appStartupAt("boot-b", "pod-b", t0.Add(12*time.Second)), ""); got != MockDroppedOutputFull {
		t.Fatalf("startup mock drop for pod-b = %q, want %q", got, MockDroppedOutputFull)
	}
	asked := 0
	if SendTestCaseOfDests([]SendTestCaseDest{{Mgr: own, Dest: "pod-b"}, {Mgr: node, Dest: "rec-app-1"}},
		"tc-pod-b-1", t0.Add(20*time.Second), t0.Add(21*time.Second), func() bool {
			asked++
			return true
		}) {
		t.Fatal("pod-b test case after pod-b startup mock loss must be left out")
	}
	if asked != 0 {
		t.Fatalf("send callback ran %d times when own left test case out, want 0", asked)
	}
	node.sharedLossMu.Lock()
	var nodeSent []string
	for _, tc := range node.sentTCs.of("rec-app-1").tcs {
		nodeSent = append(nodeSent, tc.name)
	}
	node.sharedLossMu.Unlock()
	if got := fmt.Sprint(nodeSent); got != "[tc-pod-a-1]" {
		t.Fatalf("node must not note tc-pod-b-1 when own left it out: sent=%s", got)
	}
}

// Per-Dest keying differs in behaviour from one shared dest: after pod-a's
// first test case, a lost pod-a start-up mock on the per-app manager is a
// test's (pod-a has a first) with the per-pod key, so a later pod-a test case
// outside its request is sent; with the shared recording key, pod-a has no
// first and the loss leaves the later test case out.
func TestSendTestCaseOfDestsPerDestKeyingDiffersFromSharedDest(t *testing.T) {
	for _, perPod := range []bool{true, false} {
		own, node := New(zap.NewNop()), New(zap.NewNop())
		own.SetDestinationOf(appOf, nil)
		node.SetDestinationOf(appOf, nil)
		fullLane(t, own)
		fullLane(t, node)
		queueAt(t, outQueueMaxBytes)
		t0 := time.Now().Add(-time.Minute)
		ownDest := "rec-app-1"
		if perPod {
			ownDest = "pod-a"
		}
		if !SendTestCaseOfDests([]SendTestCaseDest{{Mgr: own, Dest: ownDest}, {Mgr: node, Dest: "rec-app-1"}}, "tc1", t0.Add(10*time.Second), t0.Add(11*time.Second), nil) {
			t.Fatalf("perPod=%v: tc1 not sent", perPod)
		}
		d := sendNow(own, appStartupAt("boot-a2", "pod-a", t0.Add(12*time.Second)), "")
		if d != MockDroppedOutputFull {
			t.Fatalf("perPod=%v: drop = %q, want %q", perPod, d, MockDroppedOutputFull)
		}
		got := SendTestCaseOfDests([]SendTestCaseDest{{Mgr: own, Dest: ownDest}, {Mgr: node, Dest: "rec-app-1"}}, "tc2", t0.Add(20*time.Second), t0.Add(21*time.Second), nil)
		if got != perPod {
			t.Errorf("perPod=%v: tc2 sent=%v, want %v", perPod, got, perPod)
		}
	}
}
