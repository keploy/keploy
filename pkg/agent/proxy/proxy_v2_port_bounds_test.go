package proxy

import (
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type stubPortAddr string

func (a stubPortAddr) Network() string { return "tcp" }
func (a stubPortAddr) String() string  { return string(a) }

type stubPortConn struct {
	remote net.Addr
}

func (c stubPortConn) Read([]byte) (int, error)         { return 0, nil }
func (c stubPortConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c stubPortConn) Close() error                     { return nil }
func (c stubPortConn) LocalAddr() net.Addr              { return stubPortAddr("127.0.0.1:12345") }
func (c stubPortConn) RemoteAddr() net.Addr             { return c.remote }
func (c stubPortConn) SetDeadline(time.Time) error      { return nil }
func (c stubPortConn) SetReadDeadline(time.Time) error  { return nil }
func (c stubPortConn) SetWriteDeadline(time.Time) error { return nil }

// TestConnIsUnconditionalPassThroughSkip_PortBounds verifies that string ports
// from DstCfg.Addr and dstConn.RemoteAddr are bounds-checked to 1..65535 so
// large values (e.g. (1<<32)+443) cannot wrap mod 2^32 into PassThroughPorts.
func TestConnIsUnconditionalPassThroughSkip_PortBounds(t *testing.T) {
	baseOpts := models.OutgoingOptions{
		PassThroughPorts: []models.PassThroughRule{
			{Port: 443, Mode: models.PassThroughSkip},
		},
	}

	t.Run("dst_cfg_addr_valid_and_out_of_range", func(t *testing.T) {
		valid := baseOpts
		valid.DstCfg = &models.ConditionalDstCfg{Addr: "10.0.0.5:443"}
		if !connIsUnconditionalPassThroughSkip(valid, nil, integrations.HTTP) {
			t.Fatalf("valid DstCfg.Addr port 443 must match PassThroughPorts")
		}
		for _, badAddr := range []string{
			"10.0.0.5:0",
			"10.0.0.5:-443",
			"10.0.0.5:65536",
			"10.0.0.5:4294967739", // (1<<32) + 443
		} {
			opts := baseOpts
			opts.DstCfg = &models.ConditionalDstCfg{Addr: badAddr}
			if connIsUnconditionalPassThroughSkip(opts, nil, integrations.HTTP) {
				t.Fatalf("out-of-range DstCfg.Addr %q must never match PassThroughPorts", badAddr)
			}
		}
	})

	t.Run("remote_addr_valid_and_out_of_range", func(t *testing.T) {
		if !connIsUnconditionalPassThroughSkip(baseOpts, stubPortConn{remote: stubPortAddr("10.0.0.5:443")}, integrations.HTTP) {
			t.Fatalf("valid RemoteAddr port 443 must match PassThroughPorts")
		}
		for _, badAddr := range []string{
			"10.0.0.5:0",
			"10.0.0.5:-443",
			"10.0.0.5:65536",
			"10.0.0.5:4294967739", // (1<<32) + 443
		} {
			if connIsUnconditionalPassThroughSkip(baseOpts, stubPortConn{remote: stubPortAddr(badAddr)}, integrations.HTTP) {
				t.Fatalf("out-of-range RemoteAddr %q must never match PassThroughPorts", badAddr)
			}
		}
	})
}
