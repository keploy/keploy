package integrations

import "testing"

type stubSeqDB struct {
	MockMemDb
	view         SequenceView
	exact        bool
	trackerAhead bool
}

func (s stubSeqDB) SequenceView() (SequenceView, bool) { return s.view, s.exact }
func (s stubSeqDB) TrackerAhead() bool                 { return s.trackerAhead }

func TestOutsideTestView(t *testing.T) {
	if OutsideTestView(nil) {
		t.Fatal("nil db must not report outside test view")
	}
	if OutsideTestView(stubSeqDB{exact: false}) {
		t.Fatal("non-exact store must not report outside test view")
	}
	if !OutsideTestView(stubSeqDB{exact: true, view: SequenceView{Test: ""}}) {
		t.Fatal("exact store with empty Test must report outside test view")
	}
	if OutsideTestView(stubSeqDB{exact: true, view: SequenceView{Test: "test-1"}}) {
		t.Fatal("exact store serving an open test must NOT report outside test view")
	}
	if OutsideTestView(stubSeqDB{exact: true, view: SequenceView{Test: ""}, trackerAhead: true}) {
		t.Fatal("exact store with TrackerAhead=true must NOT report outside test view")
	}
}
