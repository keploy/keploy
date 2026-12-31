//go:build linux

package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/pkg/models"
)

// listenerDrops reads the listening socket's sk_drops through
// getsockopt(SO_MEMINFO): the kernel adds one at the listener for every SYN or
// final ACK it drops there (tcp_listendrop), an accept queue full among the
// causes (Linux 4.12 on), and one for every packet a half-open connection
// discards (tcp_check_req answering none: a client's reset of a connect it
// gave up, a retransmitted SYN, a packet out of its window), which loses no
// connection (models.ListenDrops).
func listenerDrops(rc syscall.RawConn) (uint64, error) {
	var mem [unix.SK_MEMINFO_VARS]uint32
	size := uint32(unsafe.Sizeof(mem))
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_SOCKET, unix.SO_MEMINFO,
			uintptr(unsafe.Pointer(&mem[0])), uintptr(unsafe.Pointer(&size)), 0)
	}); err != nil {
		return 0, fmt.Errorf("%w: reach the proxy's listener: %v", models.ErrProxyConnsUnsupported, err)
	}
	if errno != 0 {
		return 0, fmt.Errorf("%w: read the proxy's listener's drops (SO_MEMINFO): %v", models.ErrProxyConnsUnsupported, errno)
	}
	if size <= unix.SK_MEMINFO_DROPS*4 {
		return 0, fmt.Errorf("%w: the kernel's SO_MEMINFO has no drops (%d bytes)", models.ErrProxyConnsUnsupported, size)
	}
	return uint64(mem[unix.SK_MEMINFO_DROPS]), nil
}

// netstatPath is where a process reads its network namespace's TCP counters.
var netstatPath = "/proc/self/net/netstat"

const (
	netstatBufSize     = 16 * 1024
	netstatMaxFallback = 4 * 1024 * 1024
	tcpExtPrefix       = "TcpExt:"
	listenDropsName    = "ListenDrops"
)

// netstatReader keeps netstatPath open across ListenDrops reads, uses a single
// pread at offset 0 into a reusable 16 KB buffer (with clean fallback if the
// file exceeds 16 KB), and caches the ListenDrops column index for the last
// observed TcpExt: header line. It re-opens on error, EOF, path change, or
// network namespace switch, and closes its descriptor deterministically on
// listener/proxy teardown. Its zero value is ready to use.
type netstatReader struct {
	mu          sync.Mutex
	fd          int
	opened      bool
	closed      bool
	openPath    string
	openDev     uint64
	openIno     uint64
	sockNSLn    net.Listener
	sockDev     uint64
	sockIno     uint64
	sockNSValid bool
	buf         []byte
	cache       netstatColCache
}

// reset clears cached socket namespace and file state when a new listener is
// marked on the proxy.
func (r *netstatReader) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
	r.closed = false
	r.sockNSLn = nil
	r.sockDev = 0
	r.sockIno = 0
	r.sockNSValid = false
}

// close releases the cached file descriptor and buffers on teardown. Any
// concurrent read that slips in after close returns an error without reopening
// a descriptor.
func (r *netstatReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
	r.closed = true
	r.buf = nil
	r.cache.header = nil
	r.sockNSLn = nil
	r.sockNSValid = false
}

func (r *netstatReader) closeLocked() {
	if r.opened {
		_ = unix.Close(r.fd)
		r.fd = -1
		r.opened = false
		r.openPath = ""
		r.openDev = 0
		r.openIno = 0
	}
	r.cache.reset()
}

func socketNetNS(rc syscall.RawConn) (dev, ino uint64, err error) {
	nsfd, errno := -1, error(nil)
	if err := rc.Control(func(fd uintptr) { nsfd, errno = unix.IoctlRetInt(int(fd), unix.SIOCGSKNS) }); err != nil {
		return 0, 0, fmt.Errorf("reach the listener to tell its network namespace: %v", err)
	}
	if errno != nil {
		return 0, 0, fmt.Errorf("tell the listener's network namespace (SIOCGSKNS): %v", errno)
	}
	defer func() { _ = unix.Close(nsfd) }()
	var its unix.Stat_t
	if err := unix.Fstat(nsfd, &its); err != nil {
		return 0, 0, fmt.Errorf("tell the listener's network namespace: %v", err)
	}
	return its.Dev, its.Ino, nil
}

// read verifies that the listener belongs to the process's current network
// namespace and reads TcpExtListenDrops from netstatPath using the cached fd,
// reusable 16 KB buffer, and cached column index.
func (r *netstatReader) read(ln net.Listener, rc syscall.RawConn) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("the proxy's listener has closed")
	}
	if !r.sockNSValid || r.sockNSLn != ln {
		dev, ino, err := socketNetNS(rc)
		if err != nil {
			return 0, err
		}
		r.sockNSLn = ln
		r.sockDev = dev
		r.sockIno = ino
		r.sockNSValid = true
	}
	var own unix.Stat_t
	if err := unix.Stat("/proc/self/ns/net", &own); err != nil {
		return 0, fmt.Errorf("tell keploy's own network namespace: %v", err)
	}
	if r.sockDev != own.Dev || r.sockIno != own.Ino {
		r.closeLocked()
		return 0, errors.New("the listener is in another network namespace than keploy's process")
	}
	return r.readPathLocked(netstatPath, own.Dev, own.Ino)
}

func (r *netstatReader) readPath(path string, nsDev, nsIno uint64) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errors.New("the proxy's listener has closed")
	}
	return r.readPathLocked(path, nsDev, nsIno)
}

func (r *netstatReader) readPathLocked(path string, nsDev, nsIno uint64) (uint64, error) {
	if r.opened && (r.openPath != path || r.openDev != nsDev || r.openIno != nsIno) {
		r.closeLocked()
	}
	if len(r.buf) == 0 {
		r.buf = make([]byte, netstatBufSize)
	}
	reused := r.opened
	if !r.opened {
		if err := r.openLocked(path, nsDev, nsIno); err != nil {
			return 0, err
		}
	}
	b, err := r.preadAllLocked()
	if err != nil || len(b) == 0 {
		if reused {
			// The cached descriptor hit an error or EOF: reopen once and retry.
			r.closeLocked()
			if openErr := r.openLocked(path, nsDev, nsIno); openErr != nil {
				return 0, openErr
			}
			b, err = r.preadAllLocked()
		}
		if err != nil {
			r.closeLocked()
			return 0, fmt.Errorf("read the network namespace's TCP counters: %v", err)
		}
	}
	return r.cache.parse(b)
}

func (r *netstatReader) openLocked(path string, nsDev, nsIno uint64) error {
	var fd int
	var err error
	for {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("read the network namespace's TCP counters: %v", err)
	}
	r.fd = fd
	r.opened = true
	r.openPath = path
	r.openDev = nsDev
	r.openIno = nsIno
	return nil
}

func (r *netstatReader) preadAllLocked() ([]byte, error) {
	n, err := preadOnce(r.fd, r.buf, 0)
	if err != nil {
		return nil, err
	}
	if n < len(r.buf) {
		return r.buf[:n], nil
	}
	// File may exceed the 16 KB reusable buffer: read the remainder from
	// offset n into a temporary grown slice.
	full := make([]byte, n, n*2)
	copy(full, r.buf[:n])
	for {
		if len(full) >= netstatMaxFallback {
			return nil, fmt.Errorf("netstat file exceeds %d bytes", netstatMaxFallback)
		}
		if cap(full)-len(full) < netstatBufSize {
			grown := make([]byte, len(full), cap(full)*2)
			copy(grown, full)
			full = grown
		}
		off := len(full)
		want := cap(full) - off
		if off+want > netstatMaxFallback {
			want = netstatMaxFallback - off
		}
		k, err := preadOnce(r.fd, full[off:off+want], int64(off))
		if err != nil {
			return nil, err
		}
		if k == 0 {
			return full, nil
		}
		full = full[:off+k]
	}
}

func preadOnce(fd int, buf []byte, off int64) (int, error) {
	for {
		n, err := unix.Pread(fd, buf, off)
		if !errors.Is(err, unix.EINTR) {
			return n, err
		}
	}
}

// netstatColCache remembers the column index of ListenDrops and total field
// count for the last observed TcpExt: header line so steady-state reads verify
// the header with a single bytes.Equal and scan only the TcpExt: values line
// without allocating.
type netstatColCache struct {
	valid    bool
	header   []byte
	colIdx   int
	colCount int
}

func (c *netstatColCache) reset() {
	c.valid = false
	c.header = c.header[:0]
	c.colIdx = 0
	c.colCount = 0
}

func isNetstatSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\r' || ch == '\v' || ch == '\f'
}

func nextField(s []byte) (tok, rest []byte) {
	i := 0
	for i < len(s) && isNetstatSpace(s[i]) {
		i++
	}
	if i == len(s) {
		return nil, nil
	}
	start := i
	for i < len(s) && !isNetstatSpace(s[i]) {
		i++
	}
	return s[start:i], s[i:]
}

func parseUintDecimal(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

func (c *netstatColCache) parse(b []byte) (uint64, error) {
	var hdrLine, valLine []byte
	haveHdr, haveVal := false, false
	rem := b
	for {
		var line []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = nil
		}
		tok, rest := nextField(line)
		if len(tok) == len(tcpExtPrefix) && string(tok) == tcpExtPrefix {
			if !haveHdr {
				hdrLine = rest
				haveHdr = true
			} else {
				valLine = rest
				haveVal = true
				break
			}
		}
		if rem == nil {
			break
		}
	}
	if !haveVal {
		return 0, errors.New("the network namespace's TCP counters have no TcpExt values")
	}

	var colIdx, colCount int
	if c.valid && bytes.Equal(hdrLine, c.header) {
		colIdx = c.colIdx
		colCount = c.colCount
	} else {
		colIdx = -1
		colCount = 0
		scan := hdrLine
		for {
			tok, rest := nextField(scan)
			if len(tok) == 0 {
				break
			}
			if colIdx < 0 && len(tok) == len(listenDropsName) && string(tok) == listenDropsName {
				colIdx = colCount
			}
			colCount++
			scan = rest
		}
		if colIdx >= 0 {
			c.header = append(c.header[:0], hdrLine...)
			c.colIdx = colIdx
			c.colCount = colCount
			c.valid = true
		} else {
			c.valid = false
		}
	}

	var valTok []byte
	valCount := 0
	scan := valLine
	for {
		tok, rest := nextField(scan)
		if len(tok) == 0 {
			break
		}
		if valCount == colIdx {
			valTok = tok
		}
		valCount++
		scan = rest
	}
	if valCount != colCount {
		return 0, fmt.Errorf("the network namespace's TcpExt counters have %d values for %d names", valCount, colCount)
	}
	if colIdx < 0 {
		return 0, errors.New("the network namespace's TCP counters have no ListenDrops")
	}
	v, ok := parseUintDecimal(valTok)
	if !ok {
		_, err := strconv.ParseUint(string(valTok), 10, 64)
		return 0, fmt.Errorf("the network namespace's ListenDrops %q: %v", valTok, err)
	}
	return v, nil
}

// parseListenDrops finds TcpExtListenDrops in /proc/net/netstat's text: a
// "TcpExt:" line of names, then one of their values.
func parseListenDrops(b []byte) (uint64, error) {
	var c netstatColCache
	return c.parse(b)
}

// noFastOpen turns TCP Fast Open off on a listening socket: a Fast Open queue
// of 0 refuses every Fast Open SYN, so each connection completes its
// handshake first (set after listen(), which, under the sysctl's
// "without the socket option" bit, would give it one).
func noFastOpen(ln net.Listener) error {
	rc, err := ln.(*net.TCPListener).SyscallConn()
	if err != nil {
		return fmt.Errorf("reach the listener to turn TCP Fast Open off: %w", err)
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN, 0) }); err != nil {
		return fmt.Errorf("reach the listener to turn TCP Fast Open off: %w", err)
	}
	if serr != nil {
		return fmt.Errorf("turn TCP Fast Open off on the listener: %w", serr)
	}
	return nil
}
