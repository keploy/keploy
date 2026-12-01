package relay

import (
	"context"
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
)

// TestDestCapturedPastWaitsForFutureTarget verifies that destCapturedPast does
// not treat a target timestamp ahead of the relay's clock as already past: it
// returns past=false with a wake channel that closes once target arrives, after
// which a subsequent CapturedPast call reports past=true.
func TestDestCapturedPastWaitsForFutureTarget(t *testing.T) {
	cClient, cProxy := net.Pipe()
	dProxy, dServer := net.Pipe()
	t.Cleanup(func() {
		_ = cClient.Close()
		_ = cProxy.Close()
		_ = dProxy.Close()
		_ = dServer.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := New(Config{}, cProxy, connseq.NewUpstream(dProxy))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = cClient.Close()
		_ = dServer.Close()
		<-done
	})

	start := time.Now()
	const ahead = 80 * time.Millisecond
	target := start.Add(ahead)

	past, wake := r.DestStream().CapturedPast(target)
	if past {
		t.Fatalf("CapturedPast(%v in future) returned past=true immediately", ahead)
	}
	if wake == nil {
		t.Fatal("CapturedPast(future target) returned nil wake channel")
	}

	select {
	case <-wake:
		t.Fatal("wake channel closed immediately for future target")
	default:
	}

	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("wake channel did not close after future target elapsed")
	}

	if elapsed := time.Since(start); elapsed < ahead/2 {
		t.Fatalf("wake channel closed too early: elapsed=%v, target was %v ahead", elapsed, ahead)
	}

	if past, _ := r.DestStream().CapturedPast(target); !past {
		t.Fatal("CapturedPast(target) still false after target elapsed")
	}
}
