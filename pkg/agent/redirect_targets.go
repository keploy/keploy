package agent

import (
	"runtime"
	"sync"

	"go.keploy.io/server/v3/utils/bindaddr"
)

// RedirectTargets declares the exact, concrete IP addresses where the proxy
// and DNS listeners must bind so redirected application traffic reaches them.
// None of these addresses may be an unspecified wildcard (0.0.0.0 or ::).
type RedirectTargets struct {
	// Proxy lists the concrete addresses for the outgoing proxy TCP listener.
	// The first entry is the primary (IPv4) address returned by Addr().
	Proxy []bindaddr.SpecificAddr
	// DNS lists the concrete addresses for the DNS UDP and TCP listeners
	// (slot 0 and auxiliary per-nameserver slots).
	DNS []bindaddr.SpecificAddr
	// OptionalV6 lists IPv6 targets (such as ::1 on dual-stack hosts) whose
	// bind failure is tolerated when IPv6 is disabled on the host/loopback.
	OptionalV6 bool
}

// RedirectTargetReporter is implemented by hooks that declare the exact
// redirect target addresses they program into the kernel or shim. Both proxy
// and DNS binding derive their listeners from this single source of truth.
type RedirectTargetReporter interface {
	RedirectTargets() RedirectTargets
}

// DefaultLoopbackTargets returns the native loopback redirect targets
// (127.0.0.1 primary + optional ::1 for IPv6 loopback).
func DefaultLoopbackTargets() RedirectTargets {
	loop := []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
	return RedirectTargets{
		Proxy:      loop,
		DNS:        append([]bindaddr.SpecificAddr(nil), loop...),
		OptionalV6: true,
	}
}

var (
	redirectTargetRegistryMu sync.RWMutex
	redirectTargetRegistry   = make(map[string]func() RedirectTargets)
)

// RegisterRedirectTargets registers the pre-hook redirect target provider for
// goos (e.g. "darwin", "windows", "linux"). Native OS hook packages call this
// in init() so PreBindPorts (which runs before hook construction) binds the
// exact same concrete target set that the hook will later redirect to.
func RegisterRedirectTargets(goos string, fn func() RedirectTargets) {
	if goos == "" || fn == nil {
		return
	}
	redirectTargetRegistryMu.Lock()
	redirectTargetRegistry[goos] = fn
	redirectTargetRegistryMu.Unlock()
}

// RegisteredRedirectTargets returns the redirect targets registered for the
// current runtime.GOOS, or DefaultLoopbackTargets if none was registered.
func RegisteredRedirectTargets() RedirectTargets {
	return RegisteredRedirectTargetsForOS(runtime.GOOS)
}

// RegisteredRedirectTargetsForOS returns the redirect targets registered for
// goos, or DefaultLoopbackTargets if none was registered.
func RegisteredRedirectTargetsForOS(goos string) RedirectTargets {
	redirectTargetRegistryMu.RLock()
	fn := redirectTargetRegistry[goos]
	redirectTargetRegistryMu.RUnlock()
	if fn == nil {
		return DefaultLoopbackTargets()
	}
	t := fn()
	if len(t.Proxy) == 0 {
		t.Proxy = []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
		t.OptionalV6 = true
	}
	if len(t.DNS) == 0 {
		t.DNS = []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
		t.OptionalV6 = true
	}
	return t
}
