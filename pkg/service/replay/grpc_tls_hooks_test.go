package replay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// The replay's TLS configuration (SetReplayTLSConfig: a cluster replay's
// pinned certificate) is the one a gRPC call recorded over TLS is verified
// with, as an HTTPS test case's is: with it the call reaches the app; without
// it the certificate the system does not trust fails the call.
func TestTheReplaysTLSConfigVerifiesAGRPCCallRecordedOverTLS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "orders.test"}, DNSNames: []string{"orders.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12})),
		grpc.ForceServerCodec(bpRawCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			var in []byte
			for stream.RecvMsg(&in) == nil {
			}
			out := []byte{0x0a, 0x02, 'o', 'k'}
			return stream.SendMsg(&out)
		}))
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(server.Stop)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)

	req := models.GrpcReq{Headers: models.GrpcHeaders{
		PseudoHeaders:   map[string]string{":authority": "orders.test:" + port, ":path": "/orders.Orders/Get", ":method": "POST", ":scheme": "https"},
		OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
	}}
	req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
	tc := &models.TestCase{Version: models.GetVersion(), Kind: models.GRPC_EXPORT, Name: "test-1", AppPort: uint16(p), GrpcReq: req}

	cfg := &config.Config{}
	cfg.Test.Host = "127.0.0.1"
	cfg.Test.APITimeout = 5
	hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)
	if _, err := hooks.SimulateRequest(context.Background(), tc, "test-set-0"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("with no replay TLS configuration: %v; want the untrusted certificate to fail the call", err)
	}
	hooks.SetReplayTLSConfig(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	resp, err := hooks.SimulateRequest(context.Background(), tc, "test-set-0")
	if err != nil {
		t.Fatalf("with the replay's TLS configuration: %v", err)
	}
	if g, ok := resp.(*models.GrpcResp); !ok || len(g.AllMessages()) != 1 {
		t.Fatalf("answer %+v", resp)
	}
}
