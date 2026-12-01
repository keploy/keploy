//go:build linux

package linux

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cilium/ebpf"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// dnsCreditTTL matches KEPLOY_DNS_CREDIT_TTL_NS (2 s) in keploy/ebpf
// headers/k_tcpv4.h. dnsCreditMaxClockSkew is a small defensive tolerance
// between kernel bpf_ktime_get_ns() and userspace CLOCK_MONOTONIC while still
// failing closed on non-root time-namespace offsets.
const (
	dnsCreditTTL          = 2 * time.Second
	dnsCreditMaxClockSkew = 50 * time.Millisecond
)

// dnsSlotAlloc mirrors struct dns_slot_alloc_t in keploy/ebpf headers/k_maps.h.
type dnsSlotAlloc struct {
	Lock     structs.BpfSpinLock
	NextSlot uint32
	Overflow uint64
}

// dnsNS4Key mirrors struct dns_ns4_key_t in keploy/ebpf headers/k_structs.h.
type dnsNS4Key struct {
	IP4  uint32
	Port uint16
	Pad  uint16
}

// dnsNS6Key mirrors struct dns_ns6_key_t in keploy/ebpf headers/k_structs.h.
type dnsNS6Key struct {
	IP6  [4]uint32
	Port uint16
	Pad  uint16
}

// dnsSlotCreditKey mirrors struct dns_slot_credit_key_t in keploy/ebpf headers/k_structs.h.
type dnsSlotCreditKey struct {
	SAddr      [16]byte
	SlotPort   uint16
	AppSrcPort uint16
	TxID       uint16
	Family     uint16
}

// dnsTCPCreditKey mirrors struct dns_tcp_credit_key_t in keploy/ebpf headers/k_structs.h.
type dnsTCPCreditKey struct {
	SAddr  [16]byte
	Sport  uint16
	Family uint16
}

var (
	_ agent.DNSSlotPortsSetter    = (*Hooks)(nil)
	_ agent.DNSSlotFilterAttacher = (*Hooks)(nil)
	_ agent.TCPDNSCreditVerifier  = (*Hooks)(nil)
)

// ConsumeTCPDNSCredit looks up and atomically consumes (deletes) the one-shot
// TCP SYN credit recorded by k_dns_egress in dns_tcp_credits for peer, and
// returns true only if the credit existed and is younger than dnsCreditTTL
// (2 s on CLOCK_MONOTONIC). Missing, already-consumed, or stale entries fail
// closed (stale entries are deleted before returning false).
//
// Note: k_dns_egress stamps credits with bpf_ktime_get_ns() (root time
// namespace CLOCK_MONOTONIC) while this check reads userspace CLOCK_MONOTONIC;
// under a non-root time namespace with a monotonic offset, credits fail closed.
func (h *Hooks) ConsumeTCPDNSCredit(peer netip.AddrPort) (bool, error) {
	if !peer.IsValid() {
		return false, nil
	}
	addr := peer.Addr().Unmap()
	var tk dnsTCPCreditKey
	if addr.Is4() {
		a4 := addr.As4()
		copy(tk.SAddr[:4], a4[:])
		tk.Family = 4
	} else {
		tk.SAddr = addr.As16()
		tk.Family = 6
	}
	p := peer.Port()
	tk.Sport = (p << 8) | (p >> 8)

	h.objectsMutex.RLock()
	m := h.objects.DnsTcpCredits
	h.objectsMutex.RUnlock()
	if m == nil {
		return false, fmt.Errorf("dns_tcp_credits map is not loaded")
	}

	var ts uint64
	if err := m.Lookup(tk, &ts); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := m.Delete(tk); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return false, nil
		}
		return false, err
	}
	var nowTS unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &nowTS); err != nil {
		return false, err
	}
	nowNs := uint64(nowTS.Nano())
	if nowNs < ts {
		if ts-nowNs > uint64(dnsCreditMaxClockSkew.Nanoseconds()) {
			return false, nil
		}
		return true, nil
	}
	if nowNs-ts >= uint64(dnsCreditTTL.Nanoseconds()) {
		return false, nil
	}
	return true, nil
}

// dnsSlotOverflowPollInterval is how often Hooks.Load polls the BPF DNS slot
// overflow counters so the first overflow logs a live WARN while the agent is
// running (before shutdown). Swappable in tests.
var dnsSlotOverflowPollInterval = 500 * time.Millisecond

// AttachDNSSlotFilter attaches the BPF_PROG_TYPE_SOCKET_FILTER program
// (k_dns_slot_filter) to a UDP DNS listener (slot 0 or auxiliary slot) via
// SO_ATTACH_BPF inside ListenConfig.Control before bind(). Any datagram
// without an unconsumed per-datagram credit granted by k_dns_egress is
// silently dropped in the kernel before reaching user space.
func (h *Hooks) AttachDNSSlotFilter(rc syscall.RawConn) error {
	h.objectsMutex.RLock()
	defer h.objectsMutex.RUnlock()

	if h.objects.K_dnsSlotFilter == nil {
		return fmt.Errorf("DNS slot socket filter program is not loaded")
	}
	progFD := h.objects.K_dnsSlotFilter.FD()
	if progFD < 0 {
		return fmt.Errorf("DNS slot socket filter program FD is invalid (%d)", progFD)
	}
	var sockErr error
	if err := rc.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_BPF, progFD)
	}); err != nil {
		return fmt.Errorf("control auxiliary DNS slot socket: %w", err)
	}
	if sockErr != nil {
		return fmt.Errorf("attach SO_ATTACH_BPF DNS slot filter: %w", sockErr)
	}
	return nil
}

// SetDNSSlotPorts publishes the auxiliary UDP DNS slot ports (bound on the
// exact redirect target address over a fixed contiguous port range) to the BPF
// DNS slot maps. Each distinct nameserver claimed by an intercepted app
// receives one dedicated port, eliminating multi-nameserver SNAT clobber on
// shared UDP sockets such as Netty's DnsNameResolver.
func (h *Hooks) SetDNSSlotPorts(v4Ports, v6Ports []uint32) error {
	h.objectsMutex.RLock()
	defer h.objectsMutex.RUnlock()

	if h.objects.DnsSlotPorts4 == nil || h.objects.DnsSlotPorts6 == nil {
		return nil
	}

	h.clearDNSSlotMapsLocked()
	h.dnsOverflowWarned.Store(false)

	for i := uint32(0); i < agent.DNSMaxSlots; i++ {
		var p uint32
		if int(i) < len(v4Ports) {
			p = v4Ports[i]
		}
		if err := h.objects.DnsSlotPorts4.Update(i, p, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("update dns_slot_ports4[%d]: %w", i, err)
		}
	}
	for i := uint32(0); i < agent.DNSMaxSlots; i++ {
		var p uint32
		if int(i) < len(v6Ports) {
			p = v6Ports[i]
		}
		if err := h.objects.DnsSlotPorts6.Update(i, p, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("update dns_slot_ports6[%d]: %w", i, err)
		}
	}
	return nil
}

// ClearDNSSlotPorts logs any fail-closed slot exhaustion (if not already
// warned live), preserves the overflow total for CaptureLosses monotonicity,
// and clears all DNS slot mappings and auxiliary ports from the BPF maps so
// slots are bounded and freed cleanly on shutdown or mid-run listener failure.
func (h *Hooks) ClearDNSSlotPorts() {
	h.objectsMutex.RLock()
	defer h.objectsMutex.RUnlock()

	if h.objects.DnsSlotPorts4 == nil || h.objects.DnsSlotPorts6 == nil {
		return
	}

	v4, v6 := h.dnsSlotOverflowCountsLocked()
	if v4 > 0 {
		h.dnsOverflowCarryV4.Add(v4)
	}
	if v6 > 0 {
		h.dnsOverflowCarryV6.Add(v6)
	}
	if v4+v6 > 0 {
		h.warnDNSSlotOverflowOnce(v4, v6)
	}

	for i := uint32(0); i < agent.DNSMaxSlots; i++ {
		_ = h.objects.DnsSlotPorts4.Update(i, uint32(0), ebpf.UpdateAny)
		_ = h.objects.DnsSlotPorts6.Update(i, uint32(0), ebpf.UpdateAny)
	}
	h.clearDNSSlotMapsLocked()
}

func (h *Hooks) clearDNSSlotMapsLocked() {
	clearHashMap[dnsNS4Key, uint32](h.objects.DnsNs4ToPort)
	clearHashMap[uint32, dnsNS4Key](h.objects.DnsPort4ToNs)
	clearHashMap[dnsNS6Key, uint32](h.objects.DnsNs6ToPort)
	clearHashMap[uint32, dnsNS6Key](h.objects.DnsPort6ToNs)
	clearHashMap[dnsSlotCreditKey, uint64](h.objects.DnsSlotCredits)
	clearHashMap[dnsTCPCreditKey, uint64](h.objects.DnsTcpCredits)
	// Keep DnsRedirectedCookies intact across mid-run ClearDNSSlotPorts():
	// slot 0 (DNSPort) remains live with k_dns_slot_filter attached, so any
	// already-connected UDP DNS socket must keep earning credits on write().
	// The bounded 16384-entry LRU map is freed automatically on Hooks.unLoad().

	zero := dnsSlotAlloc{}
	if h.objects.DnsSlotAlloc4 != nil {
		_ = h.objects.DnsSlotAlloc4.Update(uint32(0), zero, ebpf.UpdateLock)
	}
	if h.objects.DnsSlotAlloc6 != nil {
		_ = h.objects.DnsSlotAlloc6.Update(uint32(0), zero, ebpf.UpdateLock)
	}
}

func clearHashMap[K comparable, V any](m *ebpf.Map) {
	if m == nil {
		return
	}
	var keys []K
	var k K
	var v V
	it := m.Iterate()
	for it.Next(&k, &v) {
		keys = append(keys, k)
	}
	for _, key := range keys {
		_ = m.Delete(key)
	}
}

// DNSSlotOverflowCounts returns the number of UDP DNS sends that failed closed
// because all 16 per-nameserver slots were exhausted (IPv4, IPv6).
func (h *Hooks) DNSSlotOverflowCounts() (v4, v6 uint64) {
	h.objectsMutex.RLock()
	defer h.objectsMutex.RUnlock()
	return h.dnsSlotOverflowCountsLocked()
}

func (h *Hooks) dnsSlotOverflowCountsLocked() (v4, v6 uint64) {
	if h.objects.DnsSlotAlloc4 != nil {
		var a dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &a, ebpf.LookupLock); err == nil {
			v4 = a.Overflow
		}
	}
	if h.objects.DnsSlotAlloc6 != nil {
		var a dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc6.LookupWithFlags(uint32(0), &a, ebpf.LookupLock); err == nil {
			v6 = a.Overflow
		}
	}
	return v4, v6
}

// warnDNSSlotOverflowOnce emits the once-per-run WARN notice when any UDP DNS
// query failed closed past the 16-nameserver slot limit.
func (h *Hooks) warnDNSSlotOverflowOnce(v4, v6 uint64) {
	warnDNSSlotOverflow(h.logger, &h.dnsOverflowWarned, v4, v6)
}

func warnDNSSlotOverflow(logger *zap.Logger, warned *atomic.Bool, v4, v6 uint64) {
	if v4 == 0 && v6 == 0 {
		return
	}
	if !warned.CompareAndSwap(false, true) {
		return
	}
	logger.Warn("DNS queries refused: exceeded 16 distinct nameserver slots",
		zap.Uint64("ipv4_overflow", v4),
		zap.Uint64("ipv6_overflow", v6),
		zap.Uint64("total_overflow", v4+v6),
		zap.Int("max_slots", agent.DNSMaxSlots))
}

// watchDNSSlotOverflow polls read every interval until ctx ends (and once more
// on ctx.Done()) so the first DNS slot overflow emits a live once-per-run WARN
// while the agent is still running, before shutdown.
func watchDNSSlotOverflow(ctx context.Context, logger *zap.Logger, read func() (uint64, uint64), warned *atomic.Bool, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	check := func() {
		v4, v6 := read()
		warnDNSSlotOverflow(logger, warned, v4, v6)
	}
	for {
		select {
		case <-ctx.Done():
			check()
			return
		case <-ticker.C:
			check()
		}
	}
}

// checkDNSSlotOverflowLocked emits the overflow WARN if not already emitted by
// the live watcher.
func (h *Hooks) checkDNSSlotOverflowLocked() {
	v4, v6 := h.dnsSlotOverflowCountsLocked()
	h.warnDNSSlotOverflowOnce(v4, v6)
}

// dnsSlotOverflowLosses reports any UDP DNS queries refused past the 16-slot
// nameserver limit as a models.CaptureLoss so capture and replay reports carry
// the notice ("N DNS queries refused: more than 16 distinct nameservers").
func (h *Hooks) dnsSlotOverflowLosses() models.CaptureLosses {
	v4, v6 := h.DNSSlotOverflowCounts()
	totalV4 := h.dnsOverflowCarryV4.Load() + v4
	totalV6 := h.dnsOverflowCarryV6.Load() + v6
	total := totalV4 + totalV6
	if total == 0 {
		return nil
	}
	return models.CaptureLosses{{
		Kind:  models.CaptureLossDNSSlotOverflow,
		Count: total,
		What:  fmt.Sprintf("ipv4=%d ipv6=%d (limit %d)", totalV4, totalV6, agent.DNSMaxSlots),
	}}
}
