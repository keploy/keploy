//go:build linux

package linux

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestWatchDNSSlotOverflow_WarnsLiveOnceBeforeShutdown(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)

	var v4Overflow atomic.Uint64
	var warned atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchDNSSlotOverflow(ctx, logger, func() (uint64, uint64) {
			return v4Overflow.Load(), 0
		}, &warned, 10*time.Millisecond)
	}()

	// Before any overflow, no WARN is emitted.
	time.Sleep(35 * time.Millisecond)
	if logs.Len() != 0 {
		t.Fatalf("expected 0 WARN logs before overflow, got %d", logs.Len())
	}

	// Trigger overflow while agent is still running (BEFORE cancel/shutdown).
	v4Overflow.Store(3)
	deadline := time.Now().Add(2 * time.Second)
	for logs.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if logs.Len() != 1 {
		t.Fatalf("expected 1 live WARN before shutdown, got %d", logs.Len())
	}
	entry := logs.All()[0]
	if entry.Message != "DNS queries refused: exceeded 16 distinct nameserver slots" {
		t.Fatalf("unexpected WARN message %q", entry.Message)
	}

	// Further overflows must NOT spam additional WARNs (once per run).
	v4Overflow.Store(10)
	time.Sleep(50 * time.Millisecond)
	if logs.Len() != 1 {
		t.Fatalf("expected once-per-run WARN, got %d logs", logs.Len())
	}

	cancel()
	<-done
	if logs.Len() != 1 {
		t.Fatalf("expected no duplicate WARN at shutdown, got %d logs", logs.Len())
	}
}

func TestDNSSlotOverflowLosses_WhatMatchesCarriedCount(t *testing.T) {
	h := NewHooks(zap.NewNop(), &config.Config{})
	h.dnsOverflowCarryV4.Store(3)
	h.dnsOverflowCarryV6.Store(2)
	losses := h.dnsSlotOverflowLosses()
	if len(losses) != 1 {
		t.Fatalf("expected 1 loss entry, got %+v", losses)
	}
	if losses[0].Kind != models.CaptureLossDNSSlotOverflow || losses[0].Count != 5 {
		t.Fatalf("loss = %+v, want Kind=CaptureLossDNSSlotOverflow Count=5", losses[0])
	}
	wantWhat := "ipv4=3 ipv6=2 (limit 16)"
	if losses[0].What != wantWhat {
		t.Fatalf("loss.What = %q, want %q (must match carried Count)", losses[0].What, wantWhat)
	}
	_ = agent.DNSMaxSlots
}
