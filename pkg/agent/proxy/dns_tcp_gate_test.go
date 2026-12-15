package proxy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// destWithSlotsAndFilterOnly implements DNSSlotPortsSetter and
// DNSSlotFilterAttacher WITHOUT TCPDNSCreditVerifier, exercising the
// fail-closed guard in both bindDNS and gateTCPDNSListener.
type destWithSlotsAndFilterOnly struct {
	fakeProxyAddrDestInfo
	fakeFilteredDNSSlotSetter
}

func TestBindDNS_SetterWithoutTCPVerifierFailsClosed(t *testing.T) {
	cfg := config.New()
	p := New(zap.NewNop(), &destWithSlotsAndFilterOnly{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"},
	}, cfg)
	p.DNSPort = 27925
	if _, _, _, _, err := p.bindDNS(context.Background()); !errors.Is(err, errTCPDNSGateMissing) {
		t.Fatalf("bindDNS error = %v, want errTCPDNSGateMissing when DestInfo implements DNSSlotPortsSetter without TCPDNSCreditVerifier", err)
	}
}

func TestGateTCPDNSListener_SetterWithoutVerifierFailsClosed(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	cfg := config.New()
	p := New(zap.New(core), &destWithSlotsAndFilterOnly{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"},
	}, cfg)

	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer func() { _ = rawLn.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gated := p.gateTCPDNSListener(ctx, rawLn)
	if gated == rawLn {
		t.Fatal("gateTCPDNSListener returned ungated listener for DNSSlotPortsSetter without TCPDNSCreditVerifier")
	}
	if logs.Len() == 0 {
		t.Fatal("expected Error log when DestInfo implements DNSSlotPortsSetter without TCPDNSCreditVerifier")
	}

	acceptErrCh := make(chan error, 1)
	go func() {
		c, aerr := gated.Accept()
		if aerr == nil {
			_ = c.Close()
		}
		acceptErrCh <- aerr
	}()

	// The gate resets the connection immediately on Accept (SetLinger(0)+Close),
	// so on loopback the RST can reach the client before connect() reads its
	// SO_ERROR. A dial error counts as the fail-closed outcome; the count check
	// below still requires the gate itself to have accepted and rejected it.
	cli, err := net.DialTimeout("tcp4", rawLn.Addr().String(), 2*time.Second)
	if err == nil {
		defer func() { _ = cli.Close() }()
		_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		if n, rerr := cli.Read(buf); rerr == nil || n > 0 {
			t.Fatalf("expected fail-closed TCP gate to reset/close connection with 0 bytes, got n=%d err=%v", n, rerr)
		}
	}
	if got := p.RejectedTCPDNSConns(); got < 1 {
		t.Fatalf("RejectedTCPDNSConns() = %d, want >= 1", got)
	}
	_ = rawLn.Close()
	<-acceptErrCh
}
