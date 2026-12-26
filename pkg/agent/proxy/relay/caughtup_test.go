package relay

import (
	"context"
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
	"go.uber.org/zap"
)

func TestRelay_CaughtUp(t *testing.T) {
	var nilRelay *Relay
	if nilRelay.CaughtUp() {
		t.Fatal("nil Relay.CaughtUp() = true, want false")
	}

	clientApp, srcConn := net.Pipe()
	dstConn, destSvc := net.Pipe()
	defer clientApp.Close()
	defer srcConn.Close()
	defer dstConn.Close()
	defer destSvc.Close()

	r := New(Config{Logger: zap.NewNop()}, srcConn, connseq.NewUpstream(dstConn))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	relayDone := make(chan error, 1)
	go func() { relayDone <- r.Run(ctx) }()

	// Drain destSvc so clientApp.Write completes promptly.
	gotUpstream := make(chan struct{})
	go func() {
		buf := make([]byte, 64)
		_, _ = destSvc.Read(buf)
		close(gotUpstream)
		for {
			if _, err := destSvc.Read(buf); err != nil {
				return
			}
		}
	}()

	if _, err := clientApp.Write([]byte("PING\r\n")); err != nil {
		t.Fatalf("clientApp.Write: %v", err)
	}
	<-gotUpstream

	// Unread bytes sit in ClientStream and parser is not blocked in Read: must be false.
	if r.CaughtUp() {
		t.Fatal("Relay.CaughtUp() = true with unread client bytes, want false")
	}

	// Consume the chunk and park in the next ReadChunk: must become true.
	if _, err := r.ClientStream().ReadChunk(); err != nil {
		t.Fatalf("ReadChunk: %v", err)
	}
	parserDone := make(chan struct{})
	go func() {
		defer close(parserDone)
		_, _ = r.ClientStream().ReadChunk()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !r.CaughtUp() {
		if time.Now().After(deadline) {
			t.Fatal("Relay.CaughtUp() stayed false after parser consumed all bytes and blocked in ReadChunk")
		}
		time.Sleep(time.Millisecond)
	}

	r.PauseTees()
	_ = r.ClientStream().Close()
	_ = r.DestStream().Close()
	<-parserDone
	cancel()
	_ = clientApp.Close()
	_ = destSvc.Close()
	<-relayDone
}
