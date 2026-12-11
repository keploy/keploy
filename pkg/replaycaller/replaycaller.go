// Package replaycaller is how keploy test shows the application the caller a
// test case recorded (TestCase.ClientAddr), as keploy record showed it the
// caller of each call it forwarded.
//
// At record, keploy's ingress forwards each call to the application from its
// own socket on the loopback, and names the call's real client to the
// application's accept() and getpeername() (the main eBPF object's
// getpeername hooks read it from ingress_callers). An application that answers
// by its caller's address (an allow-list, a localhost-only endpoint, a rate
// limit per client) was recorded answering that client. At replay the
// replayer is the client, on the loopback, and the application would answer
// it as the loopback, unlike the recording.
//
// So the replayer sends a test case that recorded a caller to the agent's API
// port, not the application's, and begins the connection with a PROXY
// protocol v1 line (Format) naming the recorded caller as its source and the
// application's port as its destination, then a line of keploy's own with the
// agent's control-plane credential (FormatAuth), which the agent checks as
// its API checks every request: the forwarder serves only the keploy run that
// owns the agent. The agent, which shares the
// application's network namespace, reads the line (Parse), dials the
// application's port from a socket it names the caller on, as record does,
// says how the dial went in one byte (AckOK, AckRefused, AckFailed), and then
// pipes the bytes both ways. A connection that does not begin with "PROXY " is
// the agent's HTTP API, as before.
//
// The answer byte is keploy's own, after the standard line: without it a
// refused dial (an application still starting) would reach the replayer as a
// connection that closed after it was accepted, where a direct dial is
// refused; the replayer re-sends a refused request, never a closed one. Dial
// turns AckRefused back into the refusal a direct dial would have been. Only a
// replayer that asked the agent whether it forwards replayed callers
// (models.CapabilityReplayCaller) sends the line: an agent that does not would
// answer it 400.
package replaycaller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Prefix is how a PROXY protocol v1 line begins: the agent's API listener
// tells a replayed call from an API request by it (an HTTP request begins
// with its method, never with it).
const Prefix = "PROXY "

// AuthPrefix begins the line a replayer sends right after its PROXY line:
// the agent's control-plane credential, as the Authorization header of its
// API carries it ("Bearer <token>"), or nothing for an agent started with
// no token. The agent checks it as its API checks every request, before it
// dials anything: the forwarder is reachable by whatever can reach the
// agent's API port, and must serve only the keploy run that owns the agent.
const AuthPrefix = "KEPLOY-AUTH"

// MaxAuthLineLen bounds the auth line, its CRLF included: a bearer token is
// 64 hex characters, so this is well past any real one.
const MaxAuthLineLen = 512

// MaxLineLen is the longest PROXY protocol v1 line, its CRLF included (the
// protocol's own bound: "PROXY TCP6" and two full IPv6 addresses and ports).
const MaxLineLen = 107

// The agent's answer to a line, one byte, before any byte of the
// application's: the application's port accepted the connection; refused it
// (nothing listens there yet); or the agent could not reach it otherwise (no
// address it may dial, a dial that failed another way).
const (
	AckOK      byte = '+'
	AckRefused byte = 'R'
	AckFailed  byte = '-'
)

// Env is the variable that turns the naming of callers off, at record and at
// replay (KEPLOY_INGRESS_CLIENT_ADDR, read the same way by the agent's hooks).
const Env = "KEPLOY_INGRESS_CLIENT_ADDR"

// Off reports whether Env's value v turns the naming of callers off: "off",
// "false", "0" or "no", in any case. Anything else, and no value, leaves it
// on, as the agent's hooks read it.
func Off(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "false", "0", "no":
		return true
	}
	return false
}

// OffInEnv reports whether this process's Env turns the naming of callers off.
func OffInEnv() bool { return Off(os.Getenv(Env)) }

// Header is what a PROXY protocol v1 line says: the connection's source (the
// caller the application is to be shown) and destination (where the
// application is to be dialed). Both of one family.
type Header struct {
	Src netip.AddrPort
	Dst netip.AddrPort
}

// For is the header a replayed test case's connection begins with: caller as
// its source, and, as its destination, the loopback of caller's family on
// appPort, the port the application listened on when the test case was
// recorded. An IPv4-mapped caller is the IPv4 one it is; a zone is dropped
// (the line cannot carry one).
func For(caller netip.AddrPort, appPort uint16) Header {
	a := caller.Addr().Unmap().WithZone("")
	dst := netip.IPv6Loopback()
	if a.Is4() {
		dst = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	return Header{Src: netip.AddrPortFrom(a, caller.Port()), Dst: netip.AddrPortFrom(dst, appPort)}
}

// Format is h as a PROXY protocol v1 line, its CRLF included: TCP4 for IPv4
// addresses, TCP6 for IPv6 ones. An error for a header Parse would refuse:
// an invalid address, a zone, or source and destination of different
// families.
func Format(h Header) ([]byte, error) {
	s, d := h.Src.Addr(), h.Dst.Addr()
	if !s.IsValid() || !d.IsValid() {
		return nil, errors.New("a PROXY line needs a valid source and destination")
	}
	if s.Zone() != "" || d.Zone() != "" {
		return nil, errors.New("a PROXY line cannot carry an IPv6 zone")
	}
	proto := "TCP4"
	switch {
	case s.Is4() && d.Is4():
	case s.Is6() && !s.Is4In6() && d.Is6() && !d.Is4In6():
		proto = "TCP6"
	default:
		return nil, fmt.Errorf("a PROXY line's source %s and destination %s must be of one family", s, d)
	}
	line := fmt.Sprintf("%s%s %s %s %d %d\r\n", Prefix, proto, s, d, h.Src.Port(), h.Dst.Port())
	if len(line) > MaxLineLen {
		return nil, fmt.Errorf("a PROXY line is at most %d bytes", MaxLineLen)
	}
	return []byte(line), nil
}

// ErrBadLine is what Parse and ReadLine refuse: a connection that begins
// with "PROXY " and then no line this package sends. The agent closes it.
var ErrBadLine = errors.New("not a PROXY protocol v1 TCP4 or TCP6 line")

// Parse reads a PROXY protocol v1 line, its CRLF included, strictly: TCP4
// with two IPv4 addresses or TCP6 with two IPv6 ones (not IPv4-mapped, no
// zone), each field separated by one space, ports in decimal with no sign
// and no leading zero, and at most MaxLineLen bytes. UNKNOWN is refused: a
// replayer that has no caller to name sends no line.
func Parse(line []byte) (Header, error) {
	var h Header
	if len(line) > MaxLineLen || !bytes.HasPrefix(line, []byte(Prefix)) || !bytes.HasSuffix(line, []byte("\r\n")) {
		return h, ErrBadLine
	}
	body := string(line[len(Prefix) : len(line)-2])
	if strings.ContainsAny(body, "\r\n") {
		return h, ErrBadLine
	}
	f := strings.Split(body, " ")
	if len(f) != 5 {
		return h, ErrBadLine
	}
	var want4 bool
	switch f[0] {
	case "TCP4":
		want4 = true
	case "TCP6":
	default:
		return h, ErrBadLine // UNKNOWN among them
	}
	addr := func(s string) (netip.Addr, bool) {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return a, false
		}
		if want4 {
			return a, a.Is4()
		}
		return a, a.Is6() && !a.Is4In6()
	}
	port := func(s string) (uint16, bool) {
		if s == "" || len(s) > 5 || (len(s) > 1 && s[0] == '0') {
			return 0, false
		}
		for _, c := range s {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
		n, err := strconv.ParseUint(s, 10, 16)
		return uint16(n), err == nil
	}
	src, ok1 := addr(f[1])
	dst, ok2 := addr(f[2])
	sp, ok3 := port(f[3])
	dp, ok4 := port(f[4])
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return h, ErrBadLine
	}
	return Header{Src: netip.AddrPortFrom(src, sp), Dst: netip.AddrPortFrom(dst, dp)}, nil
}

// FormatAuth is the auth line for auth (an Authorization header value, or
// ""), its CRLF included. An error for one ReadAuth would refuse.
func FormatAuth(auth string) ([]byte, error) {
	if strings.ContainsAny(auth, "\r\n") {
		return nil, errors.New("an auth line cannot carry a CR or LF")
	}
	line := AuthPrefix
	if auth != "" {
		line += " " + auth
	}
	line += "\r\n"
	if len(line) > MaxAuthLineLen {
		return nil, fmt.Errorf("an auth line is at most %d bytes", MaxAuthLineLen)
	}
	return []byte(line), nil
}

// ErrBadAuthLine is what ReadAuth refuses: a replayed call whose PROXY line
// is not followed by an auth line. The agent closes it.
var ErrBadAuthLine = errors.New("no KEPLOY-AUTH line after the PROXY line")

// ReadAuth reads the auth line that follows a PROXY line from r, up to and
// including its LF and no byte after it, and returns the credential it
// carries ("" for none).
func ReadAuth(r *bufio.Reader) (string, error) {
	var line []byte
	for len(line) < MaxAuthLineLen {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		line = append(line, b)
		if b != '\n' {
			continue
		}
		if len(line) < 2 || line[len(line)-2] != '\r' {
			return "", ErrBadAuthLine
		}
		s := string(line[:len(line)-2])
		switch {
		case s == AuthPrefix:
			return "", nil
		case strings.HasPrefix(s, AuthPrefix+" "):
			return s[len(AuthPrefix)+1:], nil
		}
		return "", ErrBadAuthLine
	}
	return "", ErrBadAuthLine
}

// ReadLine reads one PROXY protocol v1 line from r, up to and including its
// LF, and no byte after it (what follows stays in r, the connection's to
// pipe). More than MaxLineLen bytes with no LF is ErrBadLine, as is a line
// whose LF has no CR before it.
func ReadLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for len(line) < MaxLineLen {
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		line = append(line, b)
		if b == '\n' {
			if len(line) < 2 || line[len(line)-2] != '\r' {
				return nil, ErrBadLine
			}
			return line, nil
		}
	}
	return nil, ErrBadLine
}

// ackWait bounds the wait for the agent's answer when the dial's context
// has no deadline: the agent's own dial of the application is bounded
// (its replay handler's dial timeout), so this is only for an agent that
// stopped answering.
const ackWait = 30 * time.Second

// DialOptions are Dial's optional settings.
type DialOptions struct {
	// Remote is what the connection's RemoteAddr says: the address the
	// replayer would have dialed directly (the test's target, as its
	// transport resolved it), so that what the replayer keys by peer address
	// (the TLS addresses that already shook hands, whether the peer is the
	// loopback, the gRPC fallback's redial address) names the same address
	// for a test sent through the agent as for one sent to the application.
	// Nil: h.Dst, the application's end as the agent dials it.
	Remote net.Addr
	// Auth is the agent's control-plane credential, as its API's
	// Authorization header carries it ("Bearer <token>"), sent on the auth
	// line after the PROXY line; "" for an agent started with no token.
	Auth string
}

// Dial connects to the agent's API at via, sends h's line, and waits for the
// agent's answer: the connection, its bytes the application's from here, once
// the agent reached the application. A refusal is returned as the refusal a
// direct dial of the application would have been (it wraps
// syscall.ECONNREFUSED, as a refused connect does), so the replayer's
// re-send of a refused request is unchanged. The connection's RemoteAddr is
// o.Remote (h.Dst when nil), never the agent's address.
func Dial(ctx context.Context, via string, h Header, o DialOptions) (net.Conn, error) {
	line, err := Format(h)
	if err != nil {
		return nil, err
	}
	auth, err := FormatAuth(o.Auth)
	if err != nil {
		return nil, err
	}
	line = append(line, auth...)
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", via)
	if err != nil {
		return nil, fmt.Errorf("dial keploy's agent at %s to reach the application's port %d: %w", via, h.Dst.Port(), err)
	}
	deadline := time.Now().Add(ackWait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
	ack, err := exchange(c, line)
	if !stop() || ctx.Err() != nil {
		_ = c.Close()
		if err == nil {
			err = ctx.Err()
		}
		return nil, err
	}
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("keploy's agent at %s did not answer the replayed call's PROXY line: %w", via, err)
	}
	dst := net.TCPAddrFromAddrPort(h.Dst)
	var remote net.Addr = dst
	if o.Remote != nil {
		remote = o.Remote
	}
	switch ack {
	case AckOK:
		_ = c.SetDeadline(time.Time{})
		return &Conn{Conn: c, remote: remote}, nil
	case AckRefused:
		_ = c.Close()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: dst, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	default:
		_ = c.Close()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: dst, Err: fmt.Errorf("keploy's agent at %s could not reach the application's port %d (it answered %q)", via, h.Dst.Port(), ack)}
	}
}

// exchange writes line (the PROXY line and the auth line) on c and reads the
// agent's one-byte answer.
func exchange(c net.Conn, line []byte) (byte, error) {
	if _, err := c.Write(line); err != nil {
		return 0, err
	}
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

// Conn is a connection Dial made through the agent: its bytes are the
// application's, and its RemoteAddr is DialOptions.Remote, or the
// application's end as the agent dialed it (Header.Dst).
type Conn struct {
	net.Conn
	remote net.Addr
}

// RemoteAddr is DialOptions.Remote, or the application's end as the agent
// dialed it.
func (c *Conn) RemoteAddr() net.Addr { return c.remote }

// CloseWrite half-closes the connection to the agent, which half-closes its
// own to the application in turn.
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}
