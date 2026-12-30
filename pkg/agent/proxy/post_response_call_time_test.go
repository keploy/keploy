package proxy

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestMarkCallRoundStampsCallArrivalTime proves that MarkCallRound,
// SnapshotRound, and RoundMeta record the instant the call arrived and
// StampMark overwrites mismatch.NewReport's decision-time At with that
// call-arrival timestamp even when the miss is decided and filed later.
func TestMarkCallRoundStampsCallArrivalTime(t *testing.T) {
	logger := zap.NewNop()
	mm := NewMockManager(nil, nil, logger)

	// Verify RoundSnapshot also stamps MarkedAt when exact view is nil (unset
	// background serving inside an open scope).
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"bg-1"}, nil)
	mm.SetScopeMocks(nil, nil, true)
	beforeUnscoped := time.Now()
	unscopedSnap, unscopedOK := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	afterUnscoped := time.Now()
	if !unscopedOK || unscopedSnap.CallRound().At().IsZero() ||
		unscopedSnap.CallRound().At().Before(beforeUnscoped) || unscopedSnap.CallRound().At().After(afterUnscoped) {
		t.Fatalf("unscoped RoundSnapshot (v==nil): ok=%v At=%v, want in [%v, %v]", unscopedOK, unscopedSnap.CallRound().At(), beforeUnscoped, afterUnscoped)
	}
	mm.SetScopeMocks(nil, nil, false)
	mm.ServeExactBackground("", nil, nil)

	mm.ServeExactTest("test-1", nil)

	beforeMark := time.Now()
	call := mm.MarkCallRound()
	snap, snapOK := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.HTTP})
	meta, metaOK := mm.RoundMeta(nil)
	afterMark := time.Now()

	if !snapOK || !metaOK {
		t.Fatalf("expected SnapshotRound (%v) and RoundMeta (%v) to succeed under exact test view", snapOK, metaOK)
	}
	for name, cr := range map[string]integrations.CallRound{
		"MarkCallRound": call,
		"SnapshotRound": snap.CallRound(),
		"RoundMeta":     meta.CallRound(),
	} {
		if cr.At().IsZero() {
			t.Fatalf("%s returned zero At; want arrival timestamp", name)
		}
		if cr.At().Before(beforeMark) || cr.At().After(afterMark) {
			t.Fatalf("%s.At() = %v, want in [%v, %v]", name, cr.At(), beforeMark, afterMark)
		}
	}

	// Simulate a slow decision finishing well after the call arrived.
	time.Sleep(15 * time.Millisecond)
	decidedAt := time.Now()

	// Use mismatch.NewReport (the real builder used by HTTP, Generic, and
	// integrations parsers), which pre-populates report.At with decision-time
	// time.Now() BEFORE StampMark runs.
	for name, cr := range map[string]integrations.CallRound{
		"MarkCallRound": call,
		"SnapshotRound": snap.CallRound(),
		"RoundMeta":     meta.CallRound(),
	} {
		r := mismatch.NewReport(mismatch.ProtocolHTTP, "POST /slow").WithDestination("svc:8080").Build()
		if r.At.Before(decidedAt) {
			t.Fatalf("%s: precondition failed: NewReport.At = %v should be >= decidedAt %v", name, r.At, decidedAt)
		}
		integrations.StampMark(r, cr)
		if !r.At.Equal(cr.At()) || !r.ArrivalAt {
			t.Fatalf("%s: report.At = %v ArrivalAt=%v, want call arrival time %v with ArrivalAt=true", name, r.At, r.ArrivalAt, cr.At())
		}
		if !r.At.Before(decidedAt) {
			t.Fatalf("%s: report.At = %v is not before decidedAt = %v", name, r.At, decidedAt)
		}
	}

	report := mismatch.NewReport(mismatch.ProtocolHTTP, "POST /slow").WithDestination("svc:8080").Build()
	integrations.StampMark(report, call)

	p := &Proxy{
		logger:     logger,
		errChannel: make(chan error, 16),
	}
	p.setMockManager(mm)
	p.StartErrorDrain(t.Context())
	p.BeginTestErrorCapture()
	// End test-1's read, then file the slow call so it arrives at SetEndRead.
	if _, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1")); err != nil {
		t.Fatalf("GetMockErrors(test-1): %v", err)
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

	got, err := p.GetMockErrors(models.WithSetEndRead(context.Background()))
	if err != nil {
		t.Fatalf("GetMockErrors(set-end): %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d calls at set-end, want 1 (%+v)", len(got), got)
	}
	if !got[0].At.Equal(call.At()) || !got[0].ArrivalAt {
		t.Fatalf("UnmatchedCall.At = %v ArrivalAt=%v, want arrival time %v with ArrivalAt=true (decidedAt=%v)", got[0].At, got[0].ArrivalAt, call.At(), decidedAt)
	}
	if !got[0].Late || got[0].MadeIn != "test-1" {
		t.Fatalf("set-end in-test call = %+v, want Late=true MadeIn=test-1", got[0])
	}
}

// TestSetEndReadTrailsOfTakesPrecedenceOverMarkedTest verifies that when a
// trailing call of test-1 arrives under test-2's view at SetEndRead, proxy.go
// populates MadeIn with TrailsOf ("test-1") rather than Marked.Test ("test-2").
func TestSetEndReadTrailsOfTakesPrecedenceOverMarkedTest(t *testing.T) {
	logger := zap.NewNop()
	mm := NewMockManager(nil, nil, logger)
	mm.ServeExactTest("test-2", nil)

	call := mm.MarkCallRound()
	report := mismatch.NewReport(mismatch.ProtocolHTTP, "POST /cleanup").WithDestination("svc:8080").Build()
	report.TrailsOf = "test-1"
	integrations.StampMark(report, call)

	p := &Proxy{
		logger:     logger,
		errChannel: make(chan error, 16),
	}
	p.setMockManager(mm)
	p.StartErrorDrain(t.Context())
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

	got, err := p.GetMockErrors(models.WithSetEndRead(context.Background()))
	if err != nil {
		t.Fatalf("GetMockErrors(set-end): %v", err)
	}
	if len(got) != 1 || !got[0].Late || got[0].MadeIn != "test-1" || !got[0].ArrivalAt {
		t.Fatalf("set-end trailing call = %+v, want Late=true MadeIn=test-1 ArrivalAt=true", got)
	}

	// Answered report (Answer != "") arriving at SetEndRead must NEVER be tagged Late.
	ansReport := mismatch.NewReport(mismatch.ProtocolHTTP, "POST /ok").WithDestination("svc:8080").Build()
	ansReport.Answer = "exact"
	integrations.StampMark(ansReport, call)
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, ansReport), 0, 0, nil)
	gotAns, err := p.GetMockErrors(models.WithSetEndRead(context.Background()))
	if err != nil {
		t.Fatalf("GetMockErrors(set-end answered): %v", err)
	}
	if len(gotAns) != 1 || gotAns[0].Late || gotAns[0].Answer != "exact" {
		t.Fatalf("set-end answered report = %+v, want Late=false Answer=exact", gotAns)
	}
}

// TestSetEndReadLeavesOutsideAndHeldUnmarkedLate verifies that SetEndRead only
// tags non-held in-test misses as Late, leaving pure outside-test and Held
// misses unmarked so they stay notice-only.
func TestSetEndReadLeavesOutsideAndHeldUnmarkedLate(t *testing.T) {
	logger := zap.NewNop()
	mm := NewMockManager(nil, nil, logger)
	mm.ServeExactPool("", nil)

	p := &Proxy{
		logger:     logger,
		errChannel: make(chan error, 16),
	}
	p.setMockManager(mm)
	p.StartErrorDrain(t.Context())

	outsideCall := mm.MarkCallRound()
	outsideReport := mismatch.NewReport(mismatch.ProtocolHTTP, "POST /shutdown").WithDestination("svc:8080").Build()
	integrations.StampMark(outsideReport, outsideCall)

	heldReport := mismatch.NewReport("Kafka", "Fetch orders").WithDestination("kafka:9092").Build()
	heldReport.HeldPastWindow = true
	integrations.StampMark(heldReport, integrations.NewCallRound(1, nil).InView(true, false).OfTest("test-1"))

	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, outsideReport), 0, 0, nil)
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, heldReport), 0, 0, nil)

	got, err := p.GetMockErrors(models.WithSetEndRead(context.Background()))
	if err != nil {
		t.Fatalf("GetMockErrors(set-end): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2 (%+v)", len(got), got)
	}
	for _, c := range got {
		if c.Late {
			t.Errorf("call %q was marked Late at set-end; want Late=false (%+v)", c.ActualSummary, c)
		}
	}
}
