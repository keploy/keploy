//go:build linux && (pidmap_integration || proxyconns_integration)

package linux

import (
	"encoding/binary"
	"fmt"
	"net"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Pure-Go RTNETLINK and netns helpers used by DNS integration tests so
// cross-netns and native-IPv6 agent-IP tests run on minimal Linux 5.10 VMs
// without requiring the external iproute2 (`ip`) binary.

const (
	vethInfoPeer = 1
	nlaFNested   = 1 << 15
)

func nlAlign4(n int) int {
	return (n + 3) &^ 3
}

func appendNLA(buf []byte, typ uint16, payload []byte) []byte {
	nlaLen := 4 + len(payload)
	aligned := nlAlign4(nlaLen)
	start := len(buf)
	buf = append(buf, make([]byte, aligned)...)
	binary.LittleEndian.PutUint16(buf[start:start+2], uint16(nlaLen))
	binary.LittleEndian.PutUint16(buf[start+2:start+4], typ)
	copy(buf[start+4:], payload)
	return buf
}

func nlBuildMsg(msgType uint16, flags uint16, body []byte) []byte {
	total := unix.NLMSG_HDRLEN + len(body)
	buf := make([]byte, total)
	hdr := (*unix.NlMsghdr)(unsafe.Pointer(&buf[0]))
	hdr.Len = uint32(total)
	hdr.Type = msgType
	hdr.Flags = flags
	hdr.Seq = 1
	copy(buf[unix.NLMSG_HDRLEN:], body)
	return buf
}

func rtnetlinkDo(req []byte) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("netlink socket: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()

	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink bind: %w", err)
	}
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink send: %w", err)
	}

	resp := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, resp, 0)
	if err != nil {
		return fmt.Errorf("netlink recv: %w", err)
	}
	if n < unix.NLMSG_HDRLEN {
		return fmt.Errorf("short netlink response (%d bytes)", n)
	}
	hdr := (*unix.NlMsghdr)(unsafe.Pointer(&resp[0]))
	if hdr.Type == unix.NLMSG_ERROR {
		if n < unix.NLMSG_HDRLEN+4 {
			return fmt.Errorf("short netlink error message")
		}
		code := int32(binary.LittleEndian.Uint32(resp[unix.NLMSG_HDRLEN : unix.NLMSG_HDRLEN+4]))
		if code == 0 {
			return nil
		}
		return unix.Errno(-code)
	}
	return nil
}

func nlAddOrDelAddr(add bool, ifName string, ip net.IP, prefixLen uint8, extraFlags uint32) error {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifName, err)
	}
	var family uint8
	var ipBytes []byte
	if v4 := ip.To4(); v4 != nil {
		family = unix.AF_INET
		ipBytes = v4
	} else {
		family = unix.AF_INET6
		ipBytes = ip.To16()
	}
	var msg unix.IfAddrmsg
	msg.Family = family
	msg.Prefixlen = prefixLen
	msg.Flags = uint8(extraFlags)
	msg.Scope = unix.RT_SCOPE_UNIVERSE
	msg.Index = uint32(ifi.Index)

	body := make([]byte, unix.SizeofIfAddrmsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&msg)), unix.SizeofIfAddrmsg))
	body = appendNLA(body, unix.IFA_LOCAL, ipBytes)
	body = appendNLA(body, unix.IFA_ADDRESS, ipBytes)
	if extraFlags != 0 {
		var f [4]byte
		binary.LittleEndian.PutUint32(f[:], extraFlags)
		body = appendNLA(body, unix.IFA_FLAGS, f[:])
	}

	msgType := uint16(unix.RTM_DELADDR)
	nlFlags := uint16(unix.NLM_F_REQUEST | unix.NLM_F_ACK)
	if add {
		msgType = unix.RTM_NEWADDR
		nlFlags |= unix.NLM_F_CREATE | unix.NLM_F_EXCL
	}
	return rtnetlinkDo(nlBuildMsg(msgType, nlFlags, body))
}

func nlSetLinkUp(ifName string) error {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifName, err)
	}
	var msg unix.IfInfomsg
	msg.Family = unix.AF_UNSPEC
	msg.Index = int32(ifi.Index)
	msg.Flags = unix.IFF_UP
	msg.Change = unix.IFF_UP
	body := make([]byte, unix.SizeofIfInfomsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&msg)), unix.SizeofIfInfomsg))
	return rtnetlinkDo(nlBuildMsg(unix.RTM_NEWLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, body))
}

func nlDelLink(ifName string) error {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		return err
	}
	var msg unix.IfInfomsg
	msg.Family = unix.AF_UNSPEC
	msg.Index = int32(ifi.Index)
	body := make([]byte, unix.SizeofIfInfomsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&msg)), unix.SizeofIfInfomsg))
	return rtnetlinkDo(nlBuildMsg(unix.RTM_DELLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, body))
}

func nlCreateVeth(hostName, peerName string, peerNetnsFD int) error {
	var peerHdr unix.IfInfomsg
	peerPayload := make([]byte, unix.SizeofIfInfomsg)
	copy(peerPayload, unsafe.Slice((*byte)(unsafe.Pointer(&peerHdr)), unix.SizeofIfInfomsg))
	peerPayload = appendNLA(peerPayload, unix.IFLA_IFNAME, append([]byte(peerName), 0))
	var nsFDBytes [4]byte
	binary.LittleEndian.PutUint32(nsFDBytes[:], uint32(peerNetnsFD))
	peerPayload = appendNLA(peerPayload, unix.IFLA_NET_NS_FD, nsFDBytes[:])

	var infoData []byte
	infoData = appendNLA(infoData, vethInfoPeer, peerPayload)

	var linkInfo []byte
	linkInfo = appendNLA(linkInfo, unix.IFLA_INFO_KIND, append([]byte("veth"), 0))
	linkInfo = appendNLA(linkInfo, unix.IFLA_INFO_DATA|nlaFNested, infoData)

	var hostHdr unix.IfInfomsg
	hostHdr.Family = unix.AF_UNSPEC
	body := make([]byte, unix.SizeofIfInfomsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&hostHdr)), unix.SizeofIfInfomsg))
	body = appendNLA(body, unix.IFLA_IFNAME, append([]byte(hostName), 0))
	body = appendNLA(body, unix.IFLA_LINKINFO|nlaFNested, linkInfo)

	return rtnetlinkDo(nlBuildMsg(
		unix.RTM_NEWLINK,
		unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL,
		body,
	))
}

func nlAddDefaultRouteV4(gw net.IP) error {
	v4 := gw.To4()
	if v4 == nil {
		return fmt.Errorf("invalid IPv4 gateway %v", gw)
	}
	var msg unix.RtMsg
	msg.Family = unix.AF_INET
	msg.Table = unix.RT_TABLE_MAIN
	msg.Protocol = unix.RTPROT_BOOT
	msg.Scope = unix.RT_SCOPE_UNIVERSE
	msg.Type = unix.RTN_UNICAST
	body := make([]byte, unix.SizeofRtMsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&msg)), unix.SizeofRtMsg))
	body = appendNLA(body, unix.RTA_GATEWAY, v4)

	return rtnetlinkDo(nlBuildMsg(
		unix.RTM_NEWROUTE,
		unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL,
		body,
	))
}

// createIsolatedNetns creates a fresh network namespace without external tools
// and returns an open file descriptor referencing it. The helper goroutine
// deliberately stays locked to its OS thread until return so the Go runtime
// discards the switched thread cleanly.
func createIsolatedNetns() (int, error) {
	type res struct {
		fd  int
		err error
	}
	ch := make(chan res, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			ch <- res{err: fmt.Errorf("unshare CLONE_NEWNET: %w", err)}
			return
		}
		path := fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid())
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- res{err: fmt.Errorf("open %s: %w", path, err)}
			return
		}
		ch <- res{fd: fd}
	}()
	r := <-ch
	return r.fd, r.err
}

// runInNetnsFD executes fn on a dedicated OS thread switched into nsFD. Because
// the goroutine does not call runtime.UnlockOSThread before returning, the Go
// runtime terminates the thread cleanly without leaking the namespace change.
func runInNetnsFD(nsFD int, fn func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Setns(nsFD, unix.CLONE_NEWNET); err != nil {
			ch <- fmt.Errorf("setns: %w", err)
			return
		}
		ch <- fn()
	}()
	return <-ch
}
