// Package portholder inspects the operating system's live socket tables to
// determine whether a TCP or UDP port is already held (including wildcard
// 0.0.0.0 / [::] listeners that macOS and Windows allow a loopback listener to
// co-bind beside) without opening any probe socket.
package portholder

import "net/netip"

// Proto selects TCP or UDP socket inspection.
type Proto uint8

const (
	ProtoTCP Proto = iota + 1
	ProtoUDP
)

// Options controls socket filtering during Held queries.
type Options struct {
	// ExcludeOwnPID ignores sockets owned by the current process (useful for
	// detecting whether another process holds the port, including post-bind
	// verification on Windows where only OwningPid is exposed).
	ExcludeOwnPID bool
	// ExcludeFDs ignores specific socket file descriptors owned by the current
	// process (used on Linux and macOS for exact self-socket exclusion).
	ExcludeFDs []uintptr
	// WildcardOnly matches only unspecified wildcard binds (0.0.0.0 or ::).
	// When false, both wildcard and loopback (127.0.0.1 / ::1) binds match.
	WildcardOnly bool
}

// Held reports whether any listening TCP socket (or bound UDP socket) matches
// proto and port under opts.
func Held(proto Proto, port uint16, opts Options) (bool, error) {
	if port == 0 {
		return false, nil
	}
	return heldOS(proto, port, opts)
}

// HeldByOther reports whether another process holds proto/port on either a
// wildcard (0.0.0.0, ::) or loopback (127.0.0.1, ::1) address.
func HeldByOther(proto Proto, port uint16) (bool, error) {
	return Held(proto, port, Options{ExcludeOwnPID: true})
}

// addrMatches reports whether a socket's local address conflicts with a
// loopback Keploy listener under opts.
func addrMatches(addr netip.Addr, opts Options) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() {
		return true
	}
	if opts.WildcardOnly {
		return false
	}
	return addr.IsLoopback()
}
