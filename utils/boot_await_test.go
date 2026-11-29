package utils

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// gatedBootSink is a boot reporter's sink whose write of the report that ends
// the start waits for gate: the agent's directory as slow as it gets.
type gatedBootSink struct {
	gate chan struct{}
	mu   sync.Mutex
	last BootProgress
}

func (s *gatedBootSink) clear() error { return nil }

func (s *gatedBootSink) write(b []byte) error {
	p, err := ParseBootProgress(b)
	if err != nil {
		return err
	}
	if p.Failed || p.Ready {
		<-s.gate
	}
	s.mu.Lock()
	s.last = p
	s.mu.Unlock()
	return nil
}

func (s *gatedBootSink) lastReport() BootProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// An agent whose start failed returns from its command only once its boot
// reporter has written the report that says why (AwaitBootReport), however
// long that write takes within the bound: main exits right after, and a
// report never written leaves the CLI with the agent's bare exit status. A
// start not over yet is not waited for, and the wait is bounded.
func TestAwaitBootReportWaitsForTheReportThatEndsTheStart(t *testing.T) {
	resetBoot(t)
	t.Cleanup(StopTeardownReporting)

	sink := &gatedBootSink{gate: make(chan struct{})}
	startBootReporting(context.Background(), zap.NewNop(), sink)

	began := time.Now()
	AwaitBootReport(time.Minute)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("AwaitBootReport waited %v on a start that is not over", took)
	}

	FailBoot(errors.New("failed to replace keploy_winshim.dll: Access is denied."))
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(sink.gate)
	}()
	AwaitBootReport(time.Minute)
	if p := sink.lastReport(); !p.Failed || p.Failure == "" {
		t.Fatalf("AwaitBootReport returned before the failed start's report was written: last report %+v", p)
	}
}

func TestAwaitBootReportIsBounded(t *testing.T) {
	resetBoot(t)
	sink := &gatedBootSink{gate: make(chan struct{})}
	t.Cleanup(func() {
		close(sink.gate)
		StopTeardownReporting()
	})
	startBootReporting(context.Background(), zap.NewNop(), sink)
	FailBoot(errors.New("boom"))
	began := time.Now()
	AwaitBootReport(100 * time.Millisecond)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("AwaitBootReport(100ms) waited %v on a write that never lands", took)
	}
}
