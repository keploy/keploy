package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// A gRPC connection's calls take their sampling slots from the semaphore an
// HTTP/1.x connection takes one of (--enable-sampling), without waiting; with
// sampling off, or under --sync, they take none.
func TestGRPCSampleSharesTheIngressSamplingSemaphore(t *testing.T) {
	cfg := &config.Config{}
	if New(nil, nil, cfg).grpcSample() != nil {
		t.Fatal("sampling off, gRPC calls were sampled")
	}
	cfg.Agent.EnableSampling = 2
	cfg.Agent.Synchronous = true
	if New(nil, nil, cfg).grpcSample() != nil {
		t.Fatal("under --sync, gRPC calls were sampled")
	}
	cfg.Agent.Synchronous = false
	pm := New(nil, nil, cfg)
	sample := pm.grpcSample()
	if sample == nil {
		t.Fatal("with sampling on, gRPC calls were not sampled")
	}
	r1, ok1 := sample()
	r2, ok2 := sample()
	if !ok1 || !ok2 || len(pm.samplingSem) != 2 {
		t.Fatalf("two slots of two: %v %v, semaphore at %d", ok1, ok2, len(pm.samplingSem))
	}
	if _, ok := sample(); ok {
		t.Fatal("a third call took a slot of two")
	}
	r1()
	r1() // released twice, freed once
	if len(pm.samplingSem) != 1 {
		t.Fatalf("a release given twice freed %d slots", 2-len(pm.samplingSem))
	}
	r2()
	if len(pm.samplingSem) != 0 {
		t.Fatal("a released slot stayed taken")
	}
}

// A gRPC connection the ingress takes (handleConnection) records its calls
// under the recording's sampling: with every slot taken, a call is forwarded
// and not recorded; with one free, it is recorded.
func TestTheIngressSamplesAGRPCConnectionsCalls(t *testing.T) {
	var out, block bytes.Buffer
	fr, enc := http2.NewFramer(&out, nil), hpack.NewEncoder(&block)
	headers := func(end bool, fields ...string) {
		block.Reset()
		for i := 0; i < len(fields); i += 2 {
			if err := enc.WriteField(hpack.HeaderField{Name: fields[i], Value: fields[i+1]}); err != nil {
				t.Fatal(err)
			}
		}
		if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndStream: end, EndHeaders: true}); err != nil {
			t.Fatal(err)
		}
	}
	msg := []byte{0, 0, 0, 0, 0}
	headers(false, ":method", "POST", ":scheme", "http", ":path", "/svc.Echo/Ping", ":authority", "localhost", "content-type", "application/grpc")
	if err := fr.WriteData(1, true, msg); err != nil {
		t.Fatal(err)
	}
	req := append([]byte(clientPreface), out.Bytes()...)
	out.Reset()
	headers(false, ":status", "200", "content-type", "application/grpc")
	if err := fr.WriteData(1, false, msg); err != nil {
		t.Fatal(err)
	}
	headers(true, "grpc-status", "0")
	resp := append([]byte(nil), out.Bytes()...)

	cfg := &config.Config{}
	cfg.Agent.EnableSampling = 1
	pm := New(zap.NewNop(), nil, cfg)
	record := func() *models.TestCase {
		t.Helper()
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			if _, err := io.ReadFull(c, make([]byte, len(req))); err == nil {
				_, _ = c.Write(resp)
			}
			_, _ = io.Copy(io.Discard, c)
		}()
		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), syncMock.New(zap.NewNop())))
		defer cancel()
		tcs := make(chan *models.TestCase, 1)
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			pm.handleConnection(ctx, server, ln.Addr().String(), pm.logger, tcs, make(chan struct{}, 1), 8080)
		}()
		go func() { _, _ = client.Write(req) }()
		if _, err := io.ReadFull(client, make([]byte, len(resp))); err != nil {
			t.Fatalf("the call's response was not forwarded: %v", err)
		}
		var tc *models.TestCase
		select {
		case tc = <-tcs:
		case <-time.After(2 * time.Second):
		}
		cancel()
		<-done
		_ = client.Close()
		return tc
	}

	pm.samplingSem <- struct{}{} // another capture holds the only slot
	if tc := record(); tc != nil {
		t.Fatal("a gRPC call that found no sampling slot was recorded")
	}
	<-pm.samplingSem
	if tc := record(); tc == nil {
		t.Fatal("a gRPC call with a free sampling slot was not recorded")
	}
}
