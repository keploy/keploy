package manager

import (
	"reflect"
	"testing"
	"time"
)

func TestOpenLabeledOrphanWindow_PreservesUnlabeledAndAttributesLabeled(t *testing.T) {
	m := New(nil)
	base := time.Now().Add(-10 * time.Second)

	// Unlabeled orphan spans (e.g. capture holes, left-out exchanges) must
	// suppress via WasMockOrphanedInWindow while returning no retired-recorder
	// labels from OrphanSourcesInWindow.
	m.RecordOrphanWindow(base, base.Add(time.Second))
	closeUnlabeled := m.OpenOrphanWindow(base.Add(2 * time.Second))
	defer closeUnlabeled()

	if over, _ := m.WasMockOrphanedInWindow(base, base.Add(500*time.Millisecond)); !over {
		t.Fatal("unlabeled closed orphan span did not trigger WasMockOrphanedInWindow")
	}
	if srcs := m.OrphanSourcesInWindow(base, base.Add(500*time.Millisecond)); len(srcs) != 0 {
		t.Fatalf("unlabeled orphan span returned labels %+v, want none", srcs)
	}

	// Labeled spans are visible both while open and after closing, in
	// deterministic insertion order.
	src1 := OrphanSource{Protocol: "http2", Dest: "127.0.0.1:50051", Reason: "parser hung"}
	src2 := OrphanSource{Protocol: "redis", Dest: "127.0.0.1:6379", Reason: "parser panicked"}

	close1 := m.OpenLabeledOrphanWindow(base.Add(4*time.Second), src1)
	close2 := m.OpenLabeledOrphanWindow(base.Add(5*time.Second), src2)

	if over, _ := m.WasMockOrphanedInWindow(base.Add(4*time.Second), base.Add(6*time.Second)); !over {
		t.Fatal("labeled open orphan span did not trigger WasMockOrphanedInWindow")
	}
	got := m.OrphanSourcesInWindow(base.Add(4*time.Second), base.Add(6*time.Second))
	want := []OrphanSource{src1, src2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OrphanSourcesInWindow while open = %+v, want %+v", got, want)
	}

	close1()
	close1() // idempotent
	close2()

	gotClosed := m.OrphanSourcesInWindow(base.Add(4*time.Second), base.Add(6*time.Second))
	if !reflect.DeepEqual(gotClosed, want) {
		t.Fatalf("OrphanSourcesInWindow after close = %+v, want %+v", gotClosed, want)
	}

	// Closed labeled span via RecordLabeledOrphanWindow.
	src3 := OrphanSource{Protocol: "http", Dest: "127.0.0.1:8080", Reason: "memory cap exceeded"}
	m.RecordLabeledOrphanWindow(base.Add(-5*time.Second), base.Add(-4*time.Second), src3)
	gotRec := m.OrphanSourcesInWindow(base.Add(-5*time.Second), base.Add(-4*time.Second))
	if !reflect.DeepEqual(gotRec, []OrphanSource{src3}) {
		t.Fatalf("RecordLabeledOrphanWindow sources = %+v, want [%+v]", gotRec, src3)
	}

	// CheckedBefore and nil/zero guards must not panic.
	m.CheckedBefore(time.Now())
	var nilMgr *SyncMockManager
	nilMgr.OpenLabeledOrphanWindow(time.Now(), src1)()
	nilMgr.RecordLabeledOrphanWindow(base, base.Add(time.Second), src1)
	if srcs := nilMgr.OrphanSourcesInWindow(base, base.Add(time.Second)); srcs != nil {
		t.Fatalf("nil manager returned %+v, want nil", srcs)
	}
	m.OpenLabeledOrphanWindow(time.Time{}, src1)()
}
