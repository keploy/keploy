package pkg

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// ReplayPeerOwnerChecker reports whether the live peer TCP endpoint
// (local -> remote) belongs to the application process scope Keploy launched.
// Returning (true, nil) permits automatic TLS trust of that peer's parseable
// TLS 1.2+ certificate when no explicit TLSConfig (--app-ca) is configured.
// Any error or false return fails closed to standard SystemCertPool verification.
type ReplayPeerOwnerChecker func(ctx context.Context, local, remote netip.AddrPort) (bool, error)

// handshakeReplayTLS executes the replay client's TLS handshake on rawConn
// under one unified trust decision:
//  1. Explicit base (*tls.Config, e.g. --app-ca): clone base, enforce TLS 1.2+,
//     apply serverName if unset, merge nextProtos without mutating base, and
//     never consult checker.
//  2. Automatic peer-ownership trust (base == nil && checker != nil): perform
//     a best-effort pre-handshake anchor check, enforce TLS 1.2+ and a
//     parseable leaf X.509 certificate, and make the binding ownership
//     decision inside VerifyConnection (aborting immediately if pre-anchored
//     ownership is revoked mid-handshake, and otherwise failing closed to
//     SystemCertPool verification with non-empty ServerName enforcement).
//  3. Default / fail closed: standard crypto/tls verification against
//     SystemCertPool with TLS 1.2+.
func handshakeReplayTLS(
	ctx context.Context,
	rawConn net.Conn,
	serverName string,
	nextProtos []string,
	base *tls.Config,
	checker ReplayPeerOwnerChecker,
) (*tls.Conn, error) {
	if base != nil {
		cfg := base.Clone()
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		if cfg.ServerName == "" {
			cfg.ServerName = serverName
		}
		cfg.NextProtos = mergeNextProtos(nextProtos, cfg.NextProtos)
		tlsConn := tls.Client(rawConn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		return tlsConn, nil
	}

	if checker != nil {
		if local, remote, ok := connAddrPorts(rawConn); ok {
			// Best-effort pre-handshake anchor: records the peer identity
			// before ServerHello when the app has already accepted the socket,
			// while deferring the binding trust decision to VerifyConnection so
			// a slow accept() (where the socket is still in the kernel listen
			// queue before ServerHello) does not cause a false-negative x509
			// failure.
			preOwned, preErr := checker(ctx, local, remote)
			preAnchored := preErr == nil && preOwned

			cfg := newPeerVerifiedReplayTLSConfig(ctx, serverName, nextProtos, local, remote, preAnchored, checker)
			tlsConn := tls.Client(rawConn, cfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				return nil, err
			}
			return tlsConn, nil
		}
	}

	cfg := newDefaultReplayTLSConfig(serverName, nextProtos)
	tlsConn := tls.Client(rawConn, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return tlsConn, nil
}

// newDefaultReplayTLSConfig returns a standard TLS 1.2+ client config backed
// by Go's default SystemCertPool verification (InsecureSkipVerify is false).
func newDefaultReplayTLSConfig(serverName string, nextProtos []string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: serverName,
		NextProtos: slices.Clone(nextProtos),
	}
}

// newPeerVerifiedReplayTLSConfig returns a TLS 1.2+ client config whose
// certificate verification is performed explicitly by VerifyConnection via
// verifyReplayPeerConnection (OS-proven peer-process ownership, failing closed
// to SystemCertPool verification).
//
// When checker is nil, it returns newDefaultReplayTLSConfig so default TLS
// verification can never be bypassed without an active ownership verifier.
// Go's crypto/tls requires InsecureSkipVerify: true to bypass the built-in
// root-pool check before VerifyConnection runs; isolating that field here with
// an unconditional VerifyConnection callback keeps verification explicit and
// documents the custom-verification contract for CodeQL's
// go/disabled-certificate-check rule.
func newPeerVerifiedReplayTLSConfig(
	ctx context.Context,
	serverName string,
	nextProtos []string,
	local, remote netip.AddrPort,
	preAnchored bool,
	checker ReplayPeerOwnerChecker,
) *tls.Config {
	if checker == nil {
		return newDefaultReplayTLSConfig(serverName, nextProtos)
	}
	peerVerifiedCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		NextProtos:         slices.Clone(nextProtos),
		InsecureSkipVerify: true, // #nosec G402 -- paired unconditionally with VerifyConnection (OS-proven peer ownership or fail-closed SystemCertPool)
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyReplayPeerConnection(ctx, cs, serverName, local, remote, preAnchored, checker)
		},
	}
	return peerVerifiedCfg
}

func verifyReplayPeerConnection(
	ctx context.Context,
	cs tls.ConnectionState,
	serverName string,
	local, remote netip.AddrPort,
	preAnchored bool,
	checker ReplayPeerOwnerChecker,
) error {
	if cs.Version < tls.VersionTLS12 {
		return fmt.Errorf("replay tls negotiated unsupported version 0x%04x (minimum TLS 1.2)", cs.Version)
	}
	if len(cs.PeerCertificates) == 0 || cs.PeerCertificates[0] == nil {
		return errors.New("replay tls peer presented no certificate")
	}
	leaf, parseErr := x509.ParseCertificate(cs.PeerCertificates[0].Raw)
	if parseErr != nil {
		return fmt.Errorf("replay tls peer presented unparseable certificate: %w", parseErr)
	}
	if checker == nil {
		return errors.New("replay tls peer ownership checker is nil")
	}

	stillOwned, checkErr := checker(ctx, local, remote)
	if checkErr == nil && stillOwned {
		return nil
	}
	if preAnchored {
		// Ownership was proven before ServerHello and revoked or lost before
		// VerifyConnection completed: abort immediately without falling back.
		if checkErr != nil {
			return fmt.Errorf("replay tls peer ownership verification failed during handshake for %s -> %s: %w", local, remote, checkErr)
		}
		return fmt.Errorf("replay tls peer ownership revoked during handshake for %s -> %s", local, remote)
	}

	// Automatic peer-ownership trust did not apply: fail closed to standard
	// SystemCertPool verification, wrapping any verification failure with the
	// ownership reason and --app-ca remedy while preserving x509 error types.
	if verifyErr := verifyPeerWithSystemRoots(leaf, cs.PeerCertificates[1:], serverName); verifyErr != nil {
		reason := "peer process is not owned by the application keploy launched"
		if checkErr != nil {
			reason = checkErr.Error()
		}
		return fmt.Errorf("automatic local app TLS trust did not apply for %s (%s); if this target was not launched by keploy, pass --app-ca <ca.pem>: %w", remote, reason, verifyErr)
	}
	return nil
}

func verifyPeerWithSystemRoots(leaf *x509.Certificate, intermediates []*x509.Certificate, serverName string) error {
	return verifyPeerWithRoots(leaf, intermediates, serverName, nil)
}

func verifyPeerWithRoots(leaf *x509.Certificate, intermediates []*x509.Certificate, serverName string, roots *x509.CertPool) error {
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		return errors.New("replay tls: serverName must be non-empty for system root verification")
	}
	opts := x509.VerifyOptions{
		DNSName:       serverName,
		Roots:         roots,
		Intermediates: x509.NewCertPool(),
	}
	for _, cert := range intermediates {
		if cert != nil {
			opts.Intermediates.AddCert(cert)
		}
	}
	_, err := leaf.Verify(opts)
	return err
}

// replayTLSServerName extracts the TLS SNI / server hostname from a host or
// host:port string, stripping any port and IPv6 brackets.
func replayTLSServerName(hostPort string) string {
	host := strings.TrimSpace(hostPort)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

// mergeNextProtos prepends any protocol in required that is not already in
// existing, returning a fresh slice without mutating existing.
func mergeNextProtos(required, existing []string) []string {
	if len(required) == 0 {
		return slices.Clone(existing)
	}
	merged := make([]string, 0, len(required)+len(existing))
	for _, proto := range required {
		if !slices.Contains(existing, proto) && !slices.Contains(merged, proto) {
			merged = append(merged, proto)
		}
	}
	merged = append(merged, existing...)
	return merged
}

func connAddrPorts(conn net.Conn) (local, remote netip.AddrPort, ok bool) {
	if conn == nil {
		return netip.AddrPort{}, netip.AddrPort{}, false
	}
	local, ok = addrToAddrPort(conn.LocalAddr())
	if !ok {
		return netip.AddrPort{}, netip.AddrPort{}, false
	}
	remote, ok = addrToAddrPort(conn.RemoteAddr())
	if !ok {
		return netip.AddrPort{}, netip.AddrPort{}, false
	}
	return local, remote, true
}

func addrToAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	if addr == nil {
		return netip.AddrPort{}, false
	}
	var ap netip.AddrPort
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		ap = tcpAddr.AddrPort()
	}
	if !ap.IsValid() {
		parsed, err := netip.ParseAddrPort(addr.String())
		if err != nil {
			return netip.AddrPort{}, false
		}
		ap = parsed
	}
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	if !ap.IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() {
		return netip.AddrPort{}, false
	}
	return ap, true
}
