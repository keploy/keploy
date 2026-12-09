package replaycaller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A test case's header names its recorded caller, as the IPv4 address an
// IPv4-mapped one is, and the loopback of that family on the app's port; its
// line is the standard PROXY v1 line, which Parse reads back.
func TestATestCasesLineNamesItsCallerAndTheAppsPort(t *testing.T) {
	for _, r := range []struct {
		caller string
		line   string
	}{
		{"10.244.0.68:38068", "PROXY TCP4 10.244.0.68 127.0.0.1 38068 8080\r\n"},
		{"[::ffff:10.0.0.1]:5", "PROXY TCP4 10.0.0.1 127.0.0.1 5 8080\r\n"},
		{"[2001:db8::7]:4242", "PROXY TCP6 2001:db8::7 ::1 4242 8080\r\n"},
		{"[fe80::1%eth0]:4242", "PROXY TCP6 fe80::1 ::1 4242 8080\r\n"},
		{"[ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff]:65535", "PROXY TCP6 ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff ::1 65535 8080\r\n"},
	} {
		h := For(netip.MustParseAddrPort(r.caller), 8080)
		b, err := Format(h)
		if err != nil {
			t.Fatalf("Format(%s): %v", r.caller, err)
		}
		if string(b) != r.line {
			t.Fatalf("Format(%s) = %q, want %q", r.caller, b, r.line)
		}
		back, err := Parse(b)
		if err != nil || back != h {
			t.Fatalf("Parse(%q) = %v, %v; want %v", b, back, err, h)
		}
	}
}

// Format refuses what Parse would: mixed families, a zone, no address.
func TestFormatRefusesWhatParseWould(t *testing.T) {
	for _, h := range []Header{
		{Src: netip.MustParseAddrPort("10.0.0.1:1"), Dst: netip.MustParseAddrPort("[::1]:2")},
		{Src: netip.MustParseAddrPort("[::ffff:10.0.0.1]:1"), Dst: netip.MustParseAddrPort("[::1]:2")},
		{Src: netip.MustParseAddrPort("[fe80::1%eth0]:1"), Dst: netip.MustParseAddrPort("[::1]:2")},
		{Dst: netip.MustParseAddrPort("[::1]:2")},
	} {
		if b, err := Format(h); err == nil {
			t.Fatalf("Format(%v) = %q, want an error", h, b)
		}
	}
}

// Parse reads only the lines keploy sends, strictly.
func TestParseRefusesEveryOtherLine(t *testing.T) {
	for _, line := range []string{
		"PROXY UNKNOWN\r\n",
		"PROXY UNKNOWN 10.0.0.1 127.0.0.1 1 2\r\n",
		"PROXY TCP4 10.0.0.1 127.0.0.1 1 2\n",                    // no CR
		"PROXY TCP4 10.0.0.1 127.0.0.1 1 2",                      // no CRLF
		"PROXY TCP4 10.0.0.1 127.0.0.1 1 2\r\nmore\r\n",          // more than one line
		"PROXY TCP4 10.0.0.1  127.0.0.1 1 2\r\n",                 // two spaces
		"PROXY TCP4 10.0.0.1 127.0.0.1 1\r\n",                    // a field short
		"PROXY TCP4 10.0.0.1 127.0.0.1 1 2 3\r\n",                // a field over
		"PROXY TCP4 10.0.0.1 ::1 1 2\r\n",                        // families mixed
		"PROXY TCP6 10.0.0.1 127.0.0.1 1 2\r\n",                  // IPv4 under TCP6
		"PROXY TCP6 ::ffff:10.0.0.1 ::1 1 2\r\n",                 // IPv4-mapped under TCP6
		"PROXY TCP4 ::1 ::1 1 2\r\n",                             // IPv6 under TCP4
		"PROXY TCP6 fe80::1%eth0 ::1 1 2\r\n",                    // a zone
		"PROXY TCP4 10.0.0.1 127.0.0.1 01 2\r\n",                 // a leading zero
		"PROXY TCP4 10.0.0.1 127.0.0.1 +1 2\r\n",                 // a sign
		"PROXY TCP4 10.0.0.1 127.0.0.1 65536 2\r\n",              // too big
		"PROXY TCP4 10.0.0.1 127.0.0.1 1 x\r\n",                  // not a number
		"PROXY TCP4 10.0.0.256 127.0.0.1 1 2\r\n",                // not an address
		"proxy TCP4 10.0.0.1 127.0.0.1 1 2\r\n",                  // lower case
		"PROXY tcp4 10.0.0.1 127.0.0.1 1 2\r\n",                  // lower case
		"PROXY TCP6 " + strings.Repeat("a", 90) + " ::1 1 2\r\n", // overlong
	} {
		if h, err := Parse([]byte(line)); err == nil {
			t.Fatalf("Parse(%q) = %v, want an error", line, h)
		}
	}
	// The longest TCP6 line there is, within MaxLineLen, is taken.
	longest := "PROXY TCP6 ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff 65535 65535\r\n"
	if len(longest) > MaxLineLen {
		t.Fatalf("the longest line is %d bytes, over MaxLineLen %d", len(longest), MaxLineLen)
	}
	if _, err := Parse([]byte(longest)); err != nil {
		t.Fatalf("Parse(the longest line): %v", err)
	}
}

// ReadLine reads the line and not a byte after it, and refuses an overlong
// line or a bare LF.
func TestReadLineReadsTheLineAndNoMore(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("PROXY TCP4 10.0.0.1 127.0.0.1 1 2\r\nGET / HTTP/1.1"))
	line, err := ReadLine(r)
	if err != nil || string(line) != "PROXY TCP4 10.0.0.1 127.0.0.1 1 2\r\n" {
		t.Fatalf("ReadLine = %q, %v", line, err)
	}
	rest, _ := io.ReadAll(r)
	if string(rest) != "GET / HTTP/1.1" {
		t.Fatalf("after the line %q is left, want the request", rest)
	}
	if _, err := ReadLine(bufio.NewReader(strings.NewReader(strings.Repeat("P", 200)))); !errors.Is(err, ErrBadLine) {
		t.Fatalf("an overlong line: %v, want ErrBadLine", err)
	}
	if _, err := ReadLine(bufio.NewReader(strings.NewReader("PROXY TCP4\n"))); !errors.Is(err, ErrBadLine) {
		t.Fatalf("a bare LF: %v, want ErrBadLine", err)
	}
	if _, err := ReadLine(bufio.NewReader(strings.NewReader("PROXY TC"))); !errors.Is(err, io.EOF) {
		t.Fatalf("a cut line: %v, want EOF", err)
	}
}

// KEPLOY_INGRESS_CLIENT_ADDR's off values, read as the agent's hooks read
// them.
func TestOffReadsTheSwitchAsTheHooksDo(t *testing.T) {
	for v, want := range map[string]bool{"": false, "off": true, "OFF": true, " false ": true, "0": true, "no": true, "on": false, "1": false, "maybe": false} {
		if got := Off(v); got != want {
			t.Fatalf("Off(%q) = %v, want %v", v, got, want)
		}
	}
}

// fakeAgent accepts one connection, reads its PROXY line into lines, and
// answers ack; on AckOK it then echoes what it reads, as an application
// would answer.
func fakeAgent(t *testing.T, ack byte, close bool) (string, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	lines := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		br := bufio.NewReader(c)
		line, err := ReadLine(br)
		if err != nil {
			return
		}
		if _, err := ReadAuth(br); err != nil {
			return
		}
		lines <- string(line)
		if close {
			return
		}
		if _, err := c.Write([]byte{ack}); err != nil || ack != AckOK {
			return
		}
		_, _ = io.Copy(c, br)
	}()
	return ln.Addr().String(), lines
}

// Dial sends the line, and once the agent answers AckOK hands back the
// connection, the application's from there, whose RemoteAddr is the
// application's end.
func TestDialSendsTheLineAndHandsBackTheAppsConnection(t *testing.T) {
	via, lines := fakeAgent(t, AckOK, false)
	h := For(netip.MustParseAddrPort("10.0.0.7:4000"), 8080)
	c, err := Dial(context.Background(), via, h, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got := <-lines; got != "PROXY TCP4 10.0.0.7 127.0.0.1 4000 8080\r\n" {
		t.Fatalf("the agent read %q", got)
	}
	if got := c.RemoteAddr().String(); got != "127.0.0.1:8080" {
		t.Fatalf("RemoteAddr = %s, want the application's end 127.0.0.1:8080", got)
	}
	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Fatalf("read %q, %v", b, err)
	}
	if err := c.(*Conn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
}

// A refusal of the application's port comes back as the refusal a direct
// dial would have been (ECONNREFUSED, which the replayer re-sends on); any
// other answer, or none, is an error that is not one.
func TestDialTurnsTheAgentsAnswerIntoTheDialsOutcome(t *testing.T) {
	for _, r := range []struct {
		name    string
		ack     byte
		close   bool
		refused bool
	}{
		{"refused", AckRefused, false, true},
		{"failed", AckFailed, false, false},
		{"an answer it does not know", 'x', false, false},
		{"no answer", 0, true, false},
	} {
		t.Run(r.name, func(t *testing.T) {
			via, _ := fakeAgent(t, r.ack, r.close)
			c, err := Dial(context.Background(), via, For(netip.MustParseAddrPort("10.0.0.7:4000"), 8080), DialOptions{})
			if err == nil {
				_ = c.Close()
				t.Fatal("Dial succeeded")
			}
			if got := errors.Is(err, syscall.ECONNREFUSED); got != r.refused {
				t.Fatalf("Dial: %v; refused %v, want %v", err, got, r.refused)
			}
		})
	}
}

// The dial's context bounds the wait for the agent's answer.
func TestDialEndsWithItsContext(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer func() { _ = c.Close() }()
			time.Sleep(5 * time.Second) // never answers
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := Dial(ctx, ln.Addr().String(), For(netip.MustParseAddrPort("10.0.0.7:4000"), 8080), DialOptions{}); err == nil {
		t.Fatal("Dial succeeded with no answer")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("Dial took %v past its context", took)
	}
}

// DialOptions.Remote is what the connection says its peer is: the address
// the replayer would have dialed, not the application's end in the line.
func TestDialNamesTheGivenRemoteAsItsPeer(t *testing.T) {
	via, lines := fakeAgent(t, AckOK, false)
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 32768}
	c, err := Dial(context.Background(), via, For(netip.MustParseAddrPort("10.0.0.7:4000"), 8443), DialOptions{Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got := <-lines; got != "PROXY TCP4 10.0.0.7 127.0.0.1 4000 8443\r\n" {
		t.Fatalf("the agent read %q, want the application's own port in the line", got)
	}
	if got := c.RemoteAddr().String(); got != "127.0.0.1:32768" {
		t.Fatalf("RemoteAddr = %s, want the given remote 127.0.0.1:32768", got)
	}
}

// The auth line carries a credential, or none; ReadAuth reads it back and no
// byte after it, and refuses a line that is not one.
func TestTheAuthLineCarriesTheCredential(t *testing.T) {
	for _, auth := range []string{"Bearer " + strings.Repeat("ab", 32), ""} {
		line, err := FormatAuth(auth)
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(strings.NewReader(string(line) + "GET /"))
		got, err := ReadAuth(br)
		if err != nil || got != auth {
			t.Fatalf("ReadAuth(%q) = %q, %v, want %q", line, got, err, auth)
		}
		if rest, _ := io.ReadAll(br); string(rest) != "GET /" {
			t.Fatalf("ReadAuth read past its line: %q left", rest)
		}
	}
	if _, err := FormatAuth("Bearer x\r\nEvil: y"); err == nil {
		t.Fatal("FormatAuth took a credential with a CRLF")
	}
	for _, bad := range []string{
		"GET / HTTP/1.1\r\n",
		AuthPrefix + "X\r\n",
		AuthPrefix + " Bearer x\n",
		AuthPrefix + " " + strings.Repeat("a", MaxAuthLineLen) + "\r\n",
	} {
		if _, err := ReadAuth(bufio.NewReader(strings.NewReader(bad))); err == nil {
			t.Fatalf("ReadAuth took %q", bad)
		}
	}
}

// Dial sends the auth line right after the PROXY line.
func TestDialSendsTheAuthLineAfterTheProxyLine(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		br := bufio.NewReader(c)
		line, _ := ReadLine(br)
		auth, err := ReadAuth(br)
		got <- string(line) + "|" + auth + "|" + fmt.Sprint(err)
		_, _ = c.Write([]byte{AckOK})
	}()
	c, err := Dial(context.Background(), ln.Addr().String(), For(netip.MustParseAddrPort("10.0.0.7:4000"), 8080), DialOptions{Auth: "Bearer tok"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if g := <-got; g != "PROXY TCP4 10.0.0.7 127.0.0.1 4000 8080\r\n|Bearer tok|<nil>" {
		t.Fatalf("the agent read %q", g)
	}
}
