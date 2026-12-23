//go:build linux

// Package hooks provides functionality for managing hooks.
package linux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/bindaddr"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func NewHooks(logger *zap.Logger, cfg *config.Config) *Hooks {
	return &Hooks{
		logger:       logger,
		sess:         agent.NewSessions(),
		m:            sync.Mutex{},
		proxyIP4:     "127.0.0.1",
		proxyPort:    cfg.ProxyPort,
		dnsPort:      cfg.DNSPort,
		conf:         cfg,
		objectsMutex: sync.RWMutex{},
	}
}

type Hooks struct {
	// Common fields shared across all platforms
	logger    *zap.Logger
	sess      *agent.Sessions
	proxyIP4  string
	proxyIP6  [4]uint32
	proxyPort uint32
	dnsPort   uint32
	conf      *config.Config
	m         sync.Mutex

	// agentInfo is what SendAgentInfo last sent the kernel (agentInfoSent),
	// for SetProxyPorts and SetProxyOptionalV6 to update atomically.
	// hasOptionalV6 is true when IPv4 is present and a native IPv6 target
	// (optionalNativeV6: ::1 on non-Docker hosts, or the container's native
	// IPv6 in a dual-stack container) should be bound optionally
	// (OptionalV6=true) and published only once bound, falling back to
	// fallbackMappedV6 (IPv4-mapped) if IPv6 bind is unavailable.
	agentInfoMu      sync.Mutex
	agentInfo        structs.AgentInfo
	agentInfoSent    bool
	hasOptionalV6    bool
	optionalNativeV6 [4]uint32
	fallbackMappedV6 [4]uint32

	// Linux-specific fields
	objectsMutex sync.RWMutex // Protects eBPF objects during load/unload operations
	// proxyMarked is set once MarkProxyListener has marked the proxy's
	// listener: proxy_conns_established counts nothing before (proxyconns.go).
	proxyMarked atomic.Bool
	// app is the application's side of that count (appconns.go), started
	// once, by the first mark (appOnce); appMu guards its lost count.
	app     appConnState
	appOnce sync.Once
	appMu   sync.Mutex
	// unix is the AF_UNIX connect report (unixconn.go), under unixMu.
	unixMu sync.Mutex
	unix   *unixConn
	// udp is the proven switch's UDP watch (udpwatch.go), under udpMu; nil
	// with the switch off.
	udpMu sync.Mutex
	udp   *udpWatch
	// ready is the proven switch's readiness watch (readywatch.go), under
	// readyMu; nil with the switch off.
	readyMu sync.Mutex
	ready   *readyWatch
	// clientPIDNS is the pid namespace the registered client said it runs
	// in (config.Agent.ClientPIDNS), beside its pid in the kernel's
	// registration, under clientMu: the readiness watch reads that pid
	// through it (utils.ClientPIDIn).
	clientMu    sync.Mutex
	clientPIDNS string
	// passThroughPorts is the kernel's pass-through list the registered
	// client was given (-1 ends it), under clientMu: the application's
	// connections to those ports pass keploy by on purpose (unseen.go).
	passThroughPorts [10]int32
	// eBPF C shared maps
	clientRegistrationMap *ebpf.Map
	agentRegistrationMap  *ebpf.Map
	redirectProxyMap      *ebpf.Map

	// eBPF C shared objectsobjects
	// ebpf objects and events
	socket      link.Link
	processExit link.Link
	// instanceFork is k_instance_fork's link, attached at the first
	// SetInstance (instance.go); instanceMu guards it.
	instanceMu   sync.Mutex
	instanceFork link.Link
	// instanceLock holds this agent's cross-PID-namespace flock ownership
	// claim for the lifetime of loaded eBPF hooks.
	instanceLock *instanceLock

	connect4    link.Link
	udp4Sendmsg link.Link
	udp4Recvmsg link.Link
	gp4         link.Link
	setsockopt  link.Link
	connect6    link.Link
	udp6Sendmsg link.Link
	udp6Recvmsg link.Link
	gp6         link.Link
	dnsEgress   link.Link
	objects     bpfObjects
	cgBind4     link.Link
	cgBind6     link.Link
	cgPostBind4 link.Link
	cgPostBind6 link.Link
	// kernelPortAlloc records that BOTH post_bind hooks attached, which is
	// the precondition for telling bind4/6 to let the kernel pick the
	// application's relocated port (structs.FlagKernelPortAlloc).
	kernelPortAlloc bool
	// postBindRefused is the post_bind hook that did not attach, and why:
	// bind4/6 then pick the port each of the app's binds moves to
	// themselves. nil when both attached or ingress was not attached.
	// load says so once the agent's flags are final (sayBindFallback).
	postBindRefused *postBindRefusal

	BindEvents *ebpf.Map
	sockops    link.Link
	// sockCreate is k_sock_create's link: sys_enter_socket's backstop,
	// attached where it is.
	sockCreate link.Link
	// appConnRelease is k_app_conn_release's link: it writes how the
	// application released each connection redirected to the proxy
	// (TakeAppConnEnd).
	appConnRelease link.Link
	// stopSignal is k_stop_signal's link: it notes the stop signals other
	// processes send, which appConnRelease's records carry.
	stopSignal link.Link
	// skips reads the runs of the hooks' programs the kernel skipped
	// (skipwatch.go), from their load on.
	skips *skipWatch

	// ingress holds the application's moved ports from inside their bind
	// (ingressport.go); nil when the kernel has no sk_lookup or a step
	// failed, and keploy forwards as it did before. A call that uses its
	// maps or park holds ingressMu's read lock throughout; the hold is set,
	// cleared and closed under the write lock, so none of its maps is closed
	// while a call uses it.
	ingressMu sync.RWMutex
	ingress   *ingressHold
	// callerHooks is set once the main object's getpeername and connect
	// hooks are attached, and cleared as the hooks are unloaded: the main
	// object alone then shows the app the callers keploy names, with the
	// ingress hold or without it (ingress_steer.go, ownConnMaps).
	callerHooks atomic.Bool
	// steering is whether the agent info sent to the kernel has
	// structs.FlagIngressSteer (sendFinalAgentInfo): the bind hooks move no
	// bind.
	steering atomic.Bool
	// steeredAgain is the ports a restarted agent steers again
	// (startSteering), which WatchBindEvents gives first; under ingressMu.
	steeredAgain []uint16
	// unseen is the census of the application's connections keploy does
	// not see, and their watch (unseen.go).
	unseen unseenState
	// appSocketsFn, when set (a test), is appSockets' answer.
	appSocketsFn func() (map[uint32]bool, error)
	// shmSrc, when set (a test), is the pod's /dev/shm and namespaces the
	// steer table is kept in (shmSource), in place of this process's.
	shmSrc *recordingStartSource
	// steerTableWarn says once that the steer table could not be kept.
	steerTableWarn sync.Once

	// dnsOverflowWarned gates the once-per-run live WARN when UDP DNS queries
	// exceed the 16-nameserver slot pool; dnsOverflowCarryV4/V6 keep per-family
	// counts monotonic in CaptureLosses if ClearDNSSlotPorts resets BPF maps.
	dnsOverflowWarned  atomic.Bool
	dnsOverflowCarryV4 atomic.Uint64
	dnsOverflowCarryV6 atomic.Uint64
}

// hooksLoadFn is swapped in tests to exercise Hooks.Load background watcher
// wiring against an isolated BPF object without attaching to the root cgroup.
var hooksLoadFn = func(h *Hooks, ctx context.Context, opts agent.HookCfg, setupOpts config.Agent) error {
	return h.load(ctx, opts, setupOpts)
}

func (h *Hooks) Load(ctx context.Context, opts agent.HookCfg, setupOpts config.Agent) error {

	h.sess.Set(uint64(0), &agent.Session{
		ID: uint64(0), // need to check this one
	})
	err := hooksLoadFn(h, ctx, opts, setupOpts)
	if err != nil {
		if h.instanceLock != nil {
			_ = h.instanceLock.Release()
			h.instanceLock = nil
		}
		return privilegeFailure(err)
	}

	g, ok := ctx.Value(models.ErrGroupKey).(*errgroup.Group)
	if !ok {
		if h.instanceLock != nil {
			_ = h.instanceLock.Release()
			h.instanceLock = nil
		}
		return errors.New("failed to get the error group from the context")
	}

	// A process the kernel refuses a place in the PID maps is not tracked,
	// and nothing else would say so (pidmaps.go). Its last read, as ctx
	// ends, comes before unLoad closes the counters.
	watched := make(chan struct{})
	g.Go(func() error {
		defer close(watched)
		defer utils.Recover(h.logger)
		watchPIDMapRefusals(ctx, h.logger, h.pidMapCounts, pidMapPollInterval)
		return nil
	})

	// The entries a process leaves in the PID maps when the kernel skips
	// k_process_exit's run for its exit: deleted once the process is gone,
	// whenever the program's skip count grew (skipwatch.go).
	swept := make(chan struct{})
	g.Go(func() error {
		defer close(swept)
		defer utils.Recover(h.logger)
		t := time.NewTicker(pidMapPollInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				h.sweepIfExitsSkipped()
			}
		}
	})

	// Poll DNS slot overflow counters live while hooks are loaded so the first
	// refused query beyond 16 distinct nameservers logs a WARN immediately
	// (before shutdown).
	dnsWatched := make(chan struct{})
	g.Go(func() error {
		defer close(dnsWatched)
		defer utils.Recover(h.logger)
		watchDNSSlotOverflow(ctx, h.logger, h.DNSSlotOverflowCounts, &h.dnsOverflowWarned, dnsSlotOverflowPollInterval)
		return nil
	})

	// The application's AF_UNIX connects to sockets no member of it owns
	// (unixconn.go): calls keploy's proxy never sees.
	h.startUnixConn(ctx)

	g.Go(func() error {
		defer utils.Recover(h.logger)
		<-ctx.Done()
		<-watched
		<-swept
		<-dnsWatched
		h.unLoad(ctx, opts)

		// deleting in order to free the memory on shutdown.
		h.sess.Delete(uint64(0))
		return nil
	})

	return nil
}

// attachAndHoldIngress attaches the ingress bind hooks and, when they attach,
// starts the ingress hold with the agent's reserved ports so the park listener
// never claims a port the agent itself is about to bind.
func (h *Hooks) attachAndHoldIngress(
	ctx context.Context,
	cGroupPath string,
	objs bpfObjects,
	opts agent.HookCfg,
	setupOpts config.Agent,
	attach func(link.CgroupOptions) (link.Link, error),
	startHold func(context.Context, string, ...uint16),
) error {
	if err := h.attachIngress(cGroupPath, objs, attach); err != nil {
		if !setupOpts.MockMode {
			return err
		}
		h.logger.Warn("the ingress hooks did not attach; the app's incoming requests will not be recorded as test cases", zap.Error(err))
		return nil
	}
	// The bind hooks now move the app's bind inside bind(2) and write
	// app_port_info. Hold the moved ports from that moment, so a call
	// to one before keploy's forwarder listens is served, not refused.
	// Never let the park's [::]:0 bind steal this agent's own
	// control-plane, proxy, DNS, or configured ports.
	startHold(ctx, cGroupPath, h.ingressParkReservedPorts(opts, setupOpts)...)
	return nil
}

// attachIngress attaches the bind hooks to cGroupPath with attach
// (link.AttachCgroup; a test passes one that refuses a hook).
func (h *Hooks) attachIngress(cGroupPath string, objs bpfObjects, attach func(link.CgroupOptions) (link.Link, error)) error {
	h.BindEvents = objs.BindEvents
	cg4, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInet4Bind,
		Program: objs.K_bind4,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the bind4 cgroup hook")
		return err
	}
	h.cgBind4 = cg4

	cg6, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInet6Bind,
		Program: objs.K_bind6,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the bind6 cgroup hook")
		return err
	}
	h.cgBind6 = cg6

	// post_bind4/6 are what make the kernel-allocated relocation port
	// usable: bind4/6 set user_port = 0 so the kernel's allocator picks a
	// port that is genuinely free (BPF cannot determine that — see
	// find_free_port's comment in keploy/ebpf), and these hooks read the
	// assigned port back out and publish the bind event.
	//
	// Non-fatal on purpose, and both-or-nothing: the flag below is only
	// set when both attach, and without the flag bind4/6 pick the port
	// themselves, a free one outside the network namespace's ephemeral
	// range, or leave the bind alone when there is none (sayBindFallback
	// says which, once the agent's flags are final). So a cgroup setup
	// that rejects them still starts, while everyone else stops hitting
	// "That port is already in use" on the relocated port. This covers
	// ATTACH failure only — a program the kernel refuses to LOAD already
	// fails LoadAndAssign above and aborts the agent, the same as every
	// other program in this object.
	pb4, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInet4PostBind,
		Program: objs.K_postBind4,
	})
	if err != nil {
		h.postBindRefused = &postBindRefusal{hook: "post_bind4", err: err}
	} else {
		pb6, err := attach(link.CgroupOptions{
			Path:    cGroupPath,
			Attach:  ebpf.AttachCGroupInet6PostBind,
			Program: objs.K_postBind6,
		})
		if err != nil {
			// Detach the v4 half too. With the flag off it would never do
			// any work, and leaving it attached runs a guaranteed no-op
			// program on every AF_INET bind on the machine for the whole
			// session.
			if cerr := pb4.Close(); cerr != nil {
				h.logger.Debug("failed to detach post_bind4 after post_bind6 failed", zap.Error(cerr))
			}
			h.postBindRefused = &postBindRefusal{hook: "post_bind6", err: err}
		} else {
			h.cgPostBind4 = pb4
			h.cgPostBind6 = pb6
			h.kernelPortAlloc = true
		}
	}

	h.logger.Debug("Attached ingress redirection hooks.",
		zap.Bool("kernel_port_alloc", h.kernelPortAlloc))
	return nil
}

// sendFinalAgentInfo makes info's flags final and sends info with send
// (load's: SendAgentInfo). The downstream build's customizer
// (agent.AgentInfoCustomizer) goes first, then the flags of the hooks that
// attached, then start, which starts the watches whose flags it sets and
// fills in the rest of info. The bind hooks read the flags as sent, so only
// once send has taken them does it say where the app's binds go when a
// post_bind hook did not attach (sayBindFallback): nothing under the
// customizer's FlagObserveOnly, where the bind hooks move no bind.
func (h *Hooks) sendFinalAgentInfo(info structs.AgentInfo, start func(*structs.AgentInfo) error, send func(structs.AgentInfo) error) error {
	// Allow downstream builds to mutate AgentInfo (e.g. set the Flags
	// slot consumed by the BPF cgroup hooks) before it is written.
	if agent.AgentInfoCustomizer != nil {
		agent.AgentInfoCustomizer(&info)
	}
	// In observe-only mode the agent does not bind local DNS listeners and must
	// never redirect DNS queries; force DNSPort = -1 as defense-in-depth
	// alongside BPF's KEPLOY_FLAG_OBSERVE_ONLY guard.
	if info.Flags&structs.FlagObserveOnly != 0 {
		info.DNSPort = -1
	}

	// OR'd in after the customizer so a downstream build setting its own
	// flags cannot accidentally clear it, and only when both post_bind
	// hooks are attached — bind4/6 must not hand the port choice to the
	// kernel unless something is listening for the kernel's answer.
	if h.kernelPortAlloc {
		info.Flags |= structs.FlagKernelPortAlloc
	}
	info.Flags = classifyFlag(info.Flags, h.socket != nil)
	// The bind hooks note what the app binds for the ingress hold only
	// once both its programs are attached (ingressport.go).
	info.Flags = ingressHoldFlag(info.Flags, h.IngressHeld(), h.kernelPortAlloc && info.Flags&structs.FlagObserveOnly == 0)
	h.steering.Store(info.Flags&structs.FlagIngressSteer != 0)
	if err := start(&info); err != nil {
		return err
	}
	if err := send(info); err != nil {
		h.logger.Error("failed to send agent info to the ebpf program", zap.Error(err))
		return err
	}
	h.sayBindFallback(info.Flags)
	// The bind hooks steer from here (the flags are sent): a restarted
	// agent steers again the sockets an earlier agent of the pod steered,
	// which the application bound before this agent's hooks were there
	// (ingress_steer.go).
	h.startSteering(h.shmSource())
	return nil
}

// hookLoadOptions are the options load() loads hookSpec() with: no verifier
// log. The kernel formats the log while it verifies, and at the instruction
// and branch level the agent asked for, that log (and verifying again each
// program whose log outgrew its buffer: cilium/ebpf grows the buffer on
// ENOSPC and loads the program again) was nearly all of the load:
// keploy's hook object (bpf_x86_bpfel.o) loaded in 3.5-6.5 s with it and in
// 0.09-0.24 s without on 5.10.240, and in 0.84-1.5 s against 0.09-0.11 s on
// 6.12.40, on 4-vCPU KVM guests, every agent start, and for longer on a host
// short of CPU. A program the verifier rejects is loaded again by
// cilium/ebpf with a log (LogLevelBranch, in a buffer it grows until the log
// fits), so a rejection's *ebpf.VerifierError still carries the verifier's
// account of the failing path, which load() prints.
func hookLoadOptions() *ebpf.CollectionOptions {
	return &ebpf.CollectionOptions{}
}

// hookSpec is the collection load() loads into the kernel: the compiled
// objects, with k_sockops's program and attach types set.
func hookSpec() (*ebpf.CollectionSpec, error) {
	spec, err := loadBpf()
	if err != nil {
		return nil, err
	}

	programs := []struct {
		name  string
		pType ebpf.ProgramType
		aType ebpf.AttachType
	}{
		{"k_sockops", ebpf.SockOps, ebpf.AttachCGroupSockOps},
	}

	for _, p := range programs {
		if prog, ok := spec.Programs[p.name]; ok {
			prog.Type = p.pType
			prog.AttachType = p.aType
		}
	}
	shrinkUnswitchedMaps(spec)
	return spec, nil
}

// unswitchedMaps are the maps only the proven switch's UDP and readiness
// watches use, which
// the kernel allocates whole at load (an LRU hash, a ring buffer): with the
// switch off nothing uses them, so they are loaded at their smallest, and
// the watch costs nothing (udpwatch.go).
var unswitchedMaps = []string{"udp_peer_first", "udp_member_addrs", "udp_reply_events", "ready_socks", "ready_mains", "ready_live", "ready_listen_events", "ready_seen", "ready_holders"}

// shrinkUnswitchedMaps loads unswitchedMaps at their smallest when the
// proven switch is off: one entry, or one page for a ring buffer.
func shrinkUnswitchedMaps(spec *ebpf.CollectionSpec) {
	if provenswitch.On() {
		return
	}
	for _, name := range unswitchedMaps {
		m, ok := spec.Maps[name]
		if !ok {
			continue
		}
		if m.Type == ebpf.RingBuf {
			m.MaxEntries = uint32(os.Getpagesize())
		} else {
			m.MaxEntries = 1
		}
	}
}

func (h *Hooks) load(ctx context.Context, opts agent.HookCfg, setupOpts config.Agent) error {
	// The pass-through list is checked before anything is loaded: a run whose
	// ports the kernel cannot hold is refused at once, with nothing to undo.
	clientInfo, err := clientInfoFor(ctx, setupOpts, opts.Rules)
	if err != nil {
		return err
	}

	// Allow the current process to lock memory for eBPF resources.
	if err := rlimit.RemoveMemlock(); err != nil {
		utils.LogError(h.logger, err, "failed to lock memory for eBPF resources")
		return err
	}

	// Load pre-compiled programs and maps into the kernel.
	objs := bpfObjects{}

	spec, err := hookSpec()
	if err != nil {
		utils.LogError(h.logger, err, "failed to load BPF spec")
		return err
	}

	// Now load and assign into the kernel with the corrected spec.
	//
	// BPF_PROG_LOAD is uninterruptible while it waits in the kernel, so a load
	// stuck there leaves the agent with no log output at all and the container
	// merely "not ready". watchedCall makes that state describe itself, from
	// the thread making the call. Scoped to this one call: the rest of load()
	// attaches tracepoints and resolves cgroups, and a watchdog left running
	// across that would blame BPF_PROG_LOAD for whatever else was slow.
	err = watchedCall(h.logger, "bpf(BPF_PROG_LOAD) via ebpf.CollectionSpec.LoadAndAssign", func() error {
		return spec.LoadAndAssign(&objs, hookLoadOptions())
	})
	if err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			fmt.Printf("VERIFIER FAILURE:\n%s\n", strings.Join(ve.Log, "\n"))
		} else {
			fmt.Printf("SYSCALL FAILURE: %v\n", err)
		}
		return err
	}
	//getting all the ebpf maps with proper synchronization
	h.objectsMutex.Lock()
	h.clientRegistrationMap = objs.KeployClientRegistrationMap
	h.agentRegistrationMap = objs.KeployAgentRegistrationMap
	h.objects = objs
	// The runs of these programs the kernel skips, from here on, before
	// any attaches (skipwatch.go).
	h.skips = newSkipWatch(h.logger, objs.SocketClassifyFailures)
	h.skips.watch(programsByName(&objs.bpfPrograms))
	h.objectsMutex.Unlock()
	// ---------------

	// sys_enter_socket and k_sock_create add to target_namespace_pids and
	// excluded_pids (a classification replaces a dead process's entries
	// under the TGID, track_process); k_process_exit takes a process out of
	// both when its last thread exits, and the sweep (skipwatch.go) what a
	// skipped run of it left. Without it the maps only grow, and once
	// target_namespace_pids is full (10240 TGIDs: seconds of process churn,
	// and it takes every process in the agent's PID namespace that calls
	// socket(), of the keploy client's tree only for a native agent) no new
	// process is intercepted, so its calls go to the real dependency with
	// nothing recorded or mocked. (A refused insert is counted and reported,
	// pidmaps.go; with this hook it takes more live processes than the map
	// holds.) Attached in every mode,
	// DaemonSet and per-container targeting included: it only removes TGIDs
	// of processes that no longer exist, whoever added them. A raw
	// tracepoint, so it needs no tracefs. Attached before sys_enter_socket so
	// that no process it adds can exit unseen.
	processExit, err := link.AttachRawTracepoint(link.RawTracepointOptions{
		Name:    "sched_process_exit",
		Program: objs.K_processExit,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the sched_process_exit hook that removes exited processes from the PID maps")
		return err
	}
	h.processExit = processExit

	// In DaemonSet mode the CRD-scoped SessionReconciler is the SOLE owner of
	// target_namespace_pids — it arms exactly the recorded pods' TGIDs, and the
	// proxyless capture reads that map. The sys_enter_socket tracepoint, by
	// contrast, AUTO-REGISTERS any process doing socket() that passes the
	// in-eBPF namespace check into target_namespace_pids. On a hostPID +
	// hostNetwork DS agent that namespace check matches HOST processes
	// (init/PID 1, node daemons, short-lived forks), so the tracepoint pollutes
	// the shared map and the capture records non-target host traffic — the
	// "test-set-0 / node-daemon traffic" leak. The reconciler-armed TGIDs
	// already capture the app's ingress (no auto-detection needed), so skip the
	// tracepoint entirely in DS mode.
	// Low-latency per-container targeting (KEPLOY_TARGET_CONTAINERS set by the
	// webhook) is the same situation as DaemonSet: the enterprise exec-barrier
	// owns target_namespace_pids and scopes it to the TARGET container's cgroup.
	// sys_enter_socket would auto-register EVERY process in the pod's PID ns
	// (both target and sibling containers, keyed by host TGID), leaking sibling
	// traffic past the cgroup targeting — the same pollution the DS skip prevents.
	if os.Getenv("KEPLOY_DAEMONSET_ENABLED") == "true" || os.Getenv("KEPLOY_TARGET_CONTAINERS") != "" {
		h.logger.Info("daemonset/targeting mode: skipping sys_enter_socket PID auto-registration (target_namespace_pids is owned/scoped externally)")
	} else {
		// A perf-event attach locks the kernel's tracing event_mutex
		// (perf_trace_init), which every other tracer's attach and detach on
		// the host holds too: watched like the load.
		var socket link.Link
		err := watchedCall(h.logger, "perf_event_open (tracepoint syscalls/sys_enter_socket) via link.Tracepoint", func() error {
			var err error
			socket, err = link.Tracepoint("syscalls", "sys_enter_socket", objs.SyscallProbeEntrySocket, nil)
			return err
		})
		if err != nil {
			utils.LogError(h.logger, err, "failed to attach the tracepoint hook on sys_socket")
			return tracepointFailure(err, tracefsMounted())
		}
		h.socket = socket
	}

	h.redirectProxyMap = objs.RedirectProxyMap
	h.objects = objs

	// If an eBPF loaded hook is registered, provide a lookup so it can
	// access the maps it needs.
	if agent.EbpfLoadedHook != nil {
		if err := agent.EbpfLoadedHook(objs.lookupMap); err != nil {
			utils.LogError(h.logger, err, "EbpfLoadedHook failed; verify hook configuration/capabilities or disable the hook if not required")
			return err
		}
	}

	// Get the first-mounted cgroupv2 path.
	cGroupPath, err := agent.DetectCgroupPath(h.logger)
	if err != nil {
		utils.LogError(h.logger, err, "failed to detect the cgroup path")
		return err
	}

	// Claim a kernel-enforced flock(2) instance lock on host-shared bpffs so
	// sibling agents in other container PID namespaces recognize this live
	// instance without relying on /proc visibility. Released on unLoad (or
	// automatically by the kernel on crash/SIGKILL).
	lockDir := defaultInstanceLockDir()
	var selfInstanceID string
	if lockDir != "" {
		if il, lockErr := acquireInstanceLock(lockDir, ""); lockErr != nil {
			h.logger.Warn("Could not acquire per-instance flock; falling back to bpf_link and /proc checks",
				zap.String("lockDir", lockDir), zap.Error(lockErr))
		} else {
			h.instanceLock = il
			selfInstanceID = il.ID()
		}
	}

	// Detect and clean legacy raw-attached orphaned BPF programs from crashed
	// previous runs before attaching our new programs. Skips when any live
	// sibling holds an instance lock (even across PID namespaces), and never
	// attempts RawDetachProgram on bpf_link-owned programs.
	detectAndCleanOrphanedCgroupProgramsForInstance(h.logger, cGroupPath, lockDir, selfInstanceID)

	h.logger.Debug("Attaching SockOps...")
	sockops, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupSockOps,
		Program: objs.K_sockops,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach SockOps")
		return err
	}
	h.sockops = sockops

	// sys_enter_socket's backstop, where sys_enter_socket is attached: the
	// kernel skips runs of a tracepoint's program, and from 7.2 a syscall
	// tracepoint's programs run preemptible, so under load it misses
	// processes' socket() calls, and such a process is no target.
	// k_sock_create, a cgroup program the kernel runs for every inet
	// socket's creation, classifies by the same rule before the process's
	// first connect, send or bind reaches pid_filter (keploy/ebpf
	// keploy_ebpf.c).
	if h.socket != nil {
		sc, err := link.AttachCgroup(link.CgroupOptions{
			Path:    cGroupPath,
			Attach:  ebpf.AttachCGroupInetSockCreate,
			Program: objs.K_sockCreate,
		})
		if err != nil {
			utils.LogError(h.logger, err, "failed to attach the sock_create cgroup hook that classifies a process sys_enter_socket missed")
			return err
		}
		h.sockCreate = sc
	}

	// How the application released each connection redirected to the
	// proxy: while its process ran, or as it exited, and by what signal
	// (TakeAppConnEnd). The recorder tells by it the application's giving
	// up on a call, a fault, from its exit cutting the call, the run's end.
	// A process that handles a stop signal another process sent and exits
	// from its handler (a JVM's or .NET's default) exits with no signal in
	// its status: k_stop_signal notes the signal as it is sent, and the
	// release carries it. It is required, as the release is: without it a
	// stopped client's exit would read as the run's end, and the calls it
	// had open would record no fault.
	ss, err := link.AttachRawTracepoint(link.RawTracepointOptions{
		Name:    "signal_generate",
		Program: objs.K_stopSignal,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the signal_generate hook that notes the stop signals sent to the application")
		return err
	}
	h.stopSignal = ss
	acr, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCgroupInetSockRelease,
		Program: objs.K_appConnRelease,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the sock_release cgroup hook that says how the application released its connections")
		return err
	}
	h.appConnRelease = acr

	// Ingress is captured while recording, and in mock mode whenever requests are on, so a replay can
	// compare the app's actual responses with the recorded cases. In mock mode the wrapped process is a
	// test runner, so a failure to attach here only means no requests are recorded; the egress capture
	// the run depends on goes ahead.
	ingressCaptured := (opts.Mode == models.MODE_RECORD && !setupOpts.MockMode) || (setupOpts.MockMode && setupOpts.RecordRequests && len(agent.GetPortToSendToKernel(ctx, opts.Rules)) > 0)
	if ingressCaptured {
		if err := h.attachAndHoldIngress(ctx, cGroupPath, objs, opts, setupOpts, link.AttachCgroup, h.startIngressHold); err != nil {
			return err
		}
	}

	c4, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInet4Connect,
		Program: objs.K_connect4,
	})

	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the connect4 cgroup hook")
		return err
	}
	h.connect4 = c4

	gp4, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCgroupInet4GetPeername,
		Program: objs.K_getpeername4,
	})

	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the GetPeername4 cgroup hook")
		return err
	}
	h.gp4 = gp4

	if err := h.attachSetsockopt(cGroupPath, objs, link.AttachCgroup); err != nil {
		return err
	}

	c6, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInet6Connect,
		Program: objs.K_connect6,
	})

	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the connect6 cgroup hook")
		return err
	}
	h.connect6 = c6

	gp6, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCgroupInet6GetPeername,
		Program: objs.K_getpeername6,
	})

	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the GetPeername6 cgroup hook")
		return err
	}
	h.gp6 = gp6
	// Both families' connect and getpeername hooks are on: where ingress is
	// captured, the main object names its callers to the app, the ingress
	// hold up or not (it is best effort).
	h.callerHooks.Store(ingressCaptured)

	if err := h.attachDNSHooks(cGroupPath, objs, link.AttachCgroup); err != nil {
		return err
	}

	h.logger.Debug("keploy initialized and probes added to the kernel.")

	var agentInfo = structs.AgentInfo{}
	agentInfo.KeployAgentNsPid = uint32(os.Getpid())
	agentInfo.KeployAgentInode, agentInfo.KeployAgentDev, err = GetSelfInodeNumber()
	if err != nil {
		h.logger.Error("failed to read inode and dev of /proc/self/ns/pid for the keploy process; ensure /proc is mounted and accessible (not running under a restrictive procfs / sandbox that hides namespace files)", zap.Error(err))
		return err
	}
	agentInfo.IsDocker = 0
	if opts.IsDocker {
		agentInfo.IsDocker = 1
	}
	agentInfo.DNSPort = int32(setupOpts.DnsPort)

	// When the recording started in this PID namespace, for the eBPF
	// tracepoint to exclude the processes that were there before it: this
	// agent's load time, unless an agent before it in the same PID namespace
	// loaded first (recording_start.go).
	if setupOpts.IsDocker {
		agentInfo.RecordingStartTime = recordingStart(h.logger, hostRecordingStart())
	}

	err = h.sendFinalAgentInfo(agentInfo, func(info *structs.AgentInfo) error {
		// Under the proven switch, the application's non-DNS UDP is watched
		// for replies, and QUIC refused (udpwatch.go).
		udpFlags, err := h.startProvenUDP(cGroupPath)
		if err != nil {
			utils.LogError(h.logger, err, "failed to start the proven switch's UDP watch")
			return err
		}
		info.Flags &^= structs.FlagProvenUDP
		info.Flags |= udpFlags
		// Under the proven switch, the application's listens and the
		// progress of its start, for keploy test's readiness (readywatch.go).
		readyFlags, err := h.startProvenReady(cGroupPath, opts.IsDocker, opts.Mode)
		if err != nil {
			utils.LogError(h.logger, err, "failed to start the proven switch's readiness watch")
			return err
		}
		info.Flags &^= structs.FlagProvenReady
		info.Flags |= readyFlags

		// A client keploy cannot register would have none of its
		// pass-through ports bypassed, so the start fails here rather than
		// going on without them.
		if err := h.registerClient(clientInfo, setupOpts); err != nil {
			return fmt.Errorf("failed to register the client's pass-through ports with the kernel: %w", err)
		}
		logKernelPassThroughEgress(ctx, h.logger, setupOpts, opts.Rules)
		proxyInfo, err := h.resolveProxyInfo(ctx, setupOpts, opts)
		if err != nil {
			return err
		}
		h.logger.Debug("proxy ips", zap.String("ipv4", h.proxyIP4), zap.Any("ipv6", h.proxyIP6))
		info.Proxy = proxyInfo
		return nil
	}, h.SendAgentInfo)
	if err != nil {
		return err
	}

	// With the flag set: the kernel records the agent's own mount namespace
	// (its container), so what runs in its container is not the application's progress
	// (readywatch.go). Failing, the watch says so at each read.
	h.readyMu.Lock()
	ready := h.ready
	h.readyMu.Unlock()
	if ready != nil {
		if err := ready.selfRegistered(); err != nil {
			h.logger.Warn("the readiness watch could not record the agent's own mount namespace; keploy test cannot tell whether the application is ready", zap.Error(err))
		}
	}

	return nil
}

// resolveProxyInfo is GetProxyInfo, keeping the addresses it picked: where the
// kernel is told to send the application's connections is where the
// application reaches the proxy, and so what ProxyIPv4 reports. Looking the
// address up a second time could come back with another interface's.
func (h *Hooks) resolveProxyInfo(ctx context.Context, setupOpts config.Agent, opts agent.HookCfg) (structs.ProxyInfo, error) {
	info, optV6, hasOptV6, err := h.getProxyInfoWithOptionalV6(ctx, setupOpts, opts)
	if err != nil {
		return structs.ProxyInfo{}, err
	}
	var ip4 [4]byte
	binary.BigEndian.PutUint32(ip4[:], info.IP4)
	h.agentInfoMu.Lock()
	h.proxyIP4 = net.IP(ip4[:]).String()
	h.proxyIP6 = info.IP6
	h.fallbackMappedV6 = info.IP6
	h.optionalNativeV6 = optV6
	h.hasOptionalV6 = hasOptV6
	h.agentInfoMu.Unlock()
	return info, nil
}

// ProxyIPv4 is the IPv4 address the application reaches the proxy at, once
// Load has returned: loopback for a native agent, which shares the
// application's network namespace, and for one started with --is-docker, its
// container's own address, or loopback where the container has no IPv4
// address but loopback's, as GetProxyInfo decides.
func (h *Hooks) ProxyIPv4() string {
	return h.proxyIP4
}

// ProxyIPv6 is the native IPv6 address the application reaches the proxy at,
// once published (::1 on non-Docker hosts or the container's native IPv6 in
// dual-stack Docker mode after SetProxyOptionalV6(true) confirms the IPv6
// listener bound, or immediately for single-stack IPv6 containers), or "" when
// the proxy uses an IPv4-mapped (including hostNetwork sidecars and DaemonSet
// agents) or unset IPv6 address (in which case IPv6 DNS slots fall back to ::1).
func (h *Hooks) ProxyIPv6() string {
	h.agentInfoMu.Lock()
	ip6Words := h.proxyIP6
	h.agentInfoMu.Unlock()
	return nativeIPv6String(ip6Words)
}

func nativeIPv6String(ip6Words [4]uint32) string {
	var b [16]byte
	for i := 0; i < 4; i++ {
		binary.BigEndian.PutUint32(b[i*4:], ip6Words[i])
	}
	ip := net.IP(b[:])
	if ip.IsUnspecified() || ip.To4() != nil {
		return ""
	}
	return ip.String()
}

// RedirectTargets returns the exact concrete IP addresses for proxy and DNS
// listeners, derived from the same proxy_info written into the eBPF maps.
//
//   - Proxy: 127.0.0.1 (plus optional ::1 on non-Docker hosts with IPv6
//     redirect enabled), {127.0.0.1, containerIP} in Docker bridge mode (when
//     ProxyIPv4() is a non-loopback container IP), plus the container's native
//     IPv6 (optional in dual-stack containers where IPv4 is present; required
//     only in single-stack IPv6 pods).
//   - DNS: IPv4 is ProxyIPv4(); IPv6 is the native IPv6 target if configured
//     (required or optional), else ::1 (matching keploy/ebpf/headers/k_tcpv4.h,
//     which redirects native IPv6 DNS queries to ProxyIPv6() or ::1).
func (h *Hooks) RedirectTargets() agent.RedirectTargets {
	v4 := bindaddr.Loopback4()
	if s := strings.TrimSpace(h.ProxyIPv4()); s != "" {
		if sa, err := bindaddr.ParseSpecific(s); err == nil {
			v4 = sa
		}
	}
	v6 := bindaddr.Loopback6()
	nativeV6 := false
	if s := strings.TrimSpace(h.ProxyIPv6()); s != "" {
		if sa, err := bindaddr.ParseSpecific(s); err == nil {
			v6 = sa
			nativeV6 = true
		}
	}
	h.agentInfoMu.Lock()
	hasOpt6 := h.hasOptionalV6
	opt6Words := h.optionalNativeV6
	h.agentInfoMu.Unlock()

	var optV6 bindaddr.SpecificAddr
	haveOptAddr := false
	if hasOpt6 {
		if s := nativeIPv6String(opt6Words); s != "" {
			if sa, err := bindaddr.ParseSpecific(s); err == nil {
				optV6 = sa
				haveOptAddr = true
			}
		}
	}

	var proxyAddrs []bindaddr.SpecificAddr
	if v4 != bindaddr.Loopback4() {
		proxyAddrs = append(proxyAddrs, bindaddr.Loopback4(), v4)
	} else {
		proxyAddrs = append(proxyAddrs, v4)
	}
	if nativeV6 {
		proxyAddrs = append(proxyAddrs, v6)
	} else if haveOptAddr {
		proxyAddrs = append(proxyAddrs, optV6)
		v6 = optV6
	}
	dnsAddrs := []bindaddr.SpecificAddr{v4, v6}
	return agent.RedirectTargets{
		Proxy:      proxyAddrs,
		DNS:        dnsAddrs,
		OptionalV6: !nativeV6 || hasOpt6 || v6.Addr().IsLoopback(),
	}
}

// Compile-time proof that the Linux hooks report where the proxy is reached:
// were the method renamed, the agent's type assertion would stop matching
// and an --is-docker agent's DNS server would silently answer loopback.
var (
	_ agent.ProxyAddressReporter     = (*Hooks)(nil)
	_ agent.ProxyIPv6AddressReporter = (*Hooks)(nil)
	_ agent.RedirectTargetReporter   = (*Hooks)(nil)
	_ agent.ProxyOptionalV6Setter    = (*Hooks)(nil)
)

func (h *Hooks) unLoad(_ context.Context, opts agent.HookCfg) {
	// No caller is named from here on: the hooks that show it are going.
	h.callerHooks.Store(false)

	// closing all events
	//other

	if h.socket != nil {
		if err := h.socket.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the tracepoint hook on sys_socket")
		}
	}

	if h.processExit != nil {
		if err := h.processExit.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the sched_process_exit hook")
		}
	}

	if h.connect4 != nil {
		if err := h.connect4.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the connect4")
		}
	}

	if h.udp4Sendmsg != nil {
		if err := h.udp4Sendmsg.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the udp4 sendmsg hook")
		}
	}

	if h.udp4Recvmsg != nil {
		if err := h.udp4Recvmsg.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the udp4 recvmsg hook")
		}
	}

	if h.gp4 != nil {
		if err := h.gp4.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the gp4")
		}
	}

	if h.connect6 != nil {
		if err := h.connect6.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the connect6")
		}
	}

	if h.setsockopt != nil {
		if err := h.setsockopt.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the setsockopt hook")
		}
	}

	if h.udp6Sendmsg != nil {
		if err := h.udp6Sendmsg.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the udp6 sendmsg hook")
		}
	}
	if h.udp6Recvmsg != nil {
		if err := h.udp6Recvmsg.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the udp6 recvmsg hook")
		}
	}
	if h.gp6 != nil {
		if err := h.gp6.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the gp6")
		}
	}
	if h.dnsEgress != nil {
		if err := h.dnsEgress.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the DNS egress credit hook")
		}
	}

	if h.sockops != nil {
		h.sockops.Close()
	}
	if h.sockCreate != nil {
		if err := h.sockCreate.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the sock_create hook")
		}
	}
	if h.appConnRelease != nil {
		if err := h.appConnRelease.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the sock_release hook of the application's connections")
		}
	}
	if h.stopSignal != nil {
		if err := h.stopSignal.Close(); err != nil {
			utils.LogError(h.logger, err, "failed to close the signal_generate hook of the stop signals sent to the application")
		}
	}
	// What each program skipped in the session, read before they close.
	if h.skips != nil {
		h.objectsMutex.RLock()
		h.skips.close()
		h.objectsMutex.RUnlock()
	}

	// The UDP watch reads the objects' ring buffer: closed before them.
	// The watch stays, failed: a read after the hooks unloaded is unknown,
	// never 0.
	h.udpMu.Lock()
	if h.udp != nil {
		h.udp.fail(errors.New("the UDP watch was closed with the hooks"))
		h.udp.close()
	}
	h.udpMu.Unlock()
	h.readyMu.Lock()
	if h.ready != nil {
		h.ready.fail(errors.New("the readiness watch was closed with the hooks"))
		h.ready.close()
	}
	h.readyMu.Unlock()

	// The ingress hold's program and park go before the objects it shares
	// app_port_info with (ctx.Done already closes it; this is the backstop).
	h.closeIngressHold()

	// Close eBPF objects with proper synchronization
	h.objectsMutex.Lock()
	h.checkDNSSlotOverflowLocked()
	h.stopAppConns()
	if err := h.closeInstanceFork(); err != nil {
		utils.LogError(h.logger, err, "failed to close the sched_process_fork hook that keeps keploy instances")
	}
	if err := h.objects.Close(); err != nil {
		utils.LogError(h.logger, err, "failed to close the objects")
	}
	h.objectsMutex.Unlock()

	if h.cgBind4 != nil || h.cgBind6 != nil {
		if h.cgBind4 != nil {
			if err := h.cgBind4.Close(); err != nil {
				utils.LogError(h.logger, err, "failed to close the cgBind4")
			}
		}
		if h.cgBind6 != nil {
			if err := h.cgBind6.Close(); err != nil {
				utils.LogError(h.logger, err, "failed to close the cgBind6")
			}
		}
		if h.cgPostBind4 != nil {
			if err := h.cgPostBind4.Close(); err != nil {
				utils.LogError(h.logger, err, "failed to close the cgPostBind4")
			}
		}
		if h.cgPostBind6 != nil {
			if err := h.cgPostBind6.Close(); err != nil {
				utils.LogError(h.logger, err, "failed to close the cgPostBind6")
			}
		}

	}
	// Release the per-instance flock only after every cgroup link and eBPF
	// object owned by Hooks (including cgBind*/cgPostBind*) is closed.
	if h.instanceLock != nil {
		if err := h.instanceLock.Release(); err != nil {
			h.logger.Debug("failed to release per-instance flock", zap.Error(err))
		}
		h.instanceLock = nil
	}
	h.unseenEnd()
	h.logger.Debug("eBPF resources released successfully...")

}

// registerClient hands the kernel the client info clientInfoFor built.
func (h *Hooks) registerClient(clientInfo structs.ClientInfo, opts config.Agent) error {
	h.logger.Debug("Registering the client Info with keploy")
	h.clientMu.Lock()
	h.clientPIDNS = opts.ClientPIDNS
	h.passThroughPorts = clientInfo.PassThroughPorts
	h.clientMu.Unlock()

	return h.SendClientInfo(clientInfo)
}

// clientInfoFor is the client info registerClient hands the kernel: the mode,
// the client's pid, and the pass-through list (kernelPassThroughList), with
// keploy's own ports in it before the ports of the user's bypassRules.
func clientInfoFor(ctx context.Context, opts config.Agent, rules []models.BypassRule) (structs.ClientInfo, error) {
	clientInfo := structs.ClientInfo{}

	switch opts.Mode {
	case models.MODE_RECORD:
		clientInfo.Mode = uint32(1)
	case models.MODE_TEST:
		clientInfo.Mode = uint32(2)
	default:
		clientInfo.Mode = uint32(0)
	}

	own, user := passThroughSources(ctx, opts, rules)
	var ownPorts []uint
	for _, s := range own {
		ownPorts = append(ownPorts, s.Ports...)
	}
	list, err := kernelPassThroughList(ownPorts, user.Ports)
	if err != nil {
		return structs.ClientInfo{}, err
	}
	clientInfo.PassThroughPorts = list
	clientInfo.ClientNSPID = opts.ClientNSPID
	return clientInfo, nil
}

// passThroughSources is each knob that puts ports in the kernel's pass-through
// list, with its ports: keploy's own (own), then the user's port-only
// bypassRules (user).
func passThroughSources(ctx context.Context, opts config.Agent, rules []models.BypassRule) (own []agent.PassThroughSource, user agent.PassThroughSource) {
	if agent.ExtraPassThroughPortsHook != nil {
		own = append(own, agent.PassThroughSource{
			Knob:  "a pass-through port this build registers (RegisterExtraPassThroughPortsHook)",
			Ports: agent.ExtraPassThroughPortsHook(),
		})
	}

	// Mock mode: the wrapped test runner calls the agent's own HTTP server
	// (the /agent/scope/* API) at localhost:<AgentPort>. That process is inside
	// the intercepted PID tree, so without bypassing this port the runner's
	// scope calls would be redirected into the proxy instead of reaching the
	// agent. Kernel-level bypass the agent's own control port.
	if opts.MockMode && opts.AgentPort != 0 {
		own = append(own, agent.PassThroughSource{
			Knob:  "keploy mock's agent API port",
			Ports: []uint{uint(opts.AgentPort)},
		})
	}

	return own, agent.PassThroughSource{
		Knob:  "bypassRules naming only a port",
		Ports: agent.GetPortToSendToKernel(ctx, rules),
	}
}

// logKernelPassThroughEgress names, in a replay, each knob whose ports the
// kernel hands to their real destination: keploy neither serves nor reports a
// connection to one, so each is real egress. The list holds every port or the
// run was refused (kernelPassThroughList), so no knob is named for a port the
// kernel does not leave alone.
func logKernelPassThroughEgress(ctx context.Context, logger *zap.Logger, opts config.Agent, rules []models.BypassRule) {
	if opts.Mode != models.MODE_TEST {
		return
	}
	own, user := passThroughSources(ctx, opts, rules)
	for _, s := range append(own, user) {
		if len(s.Ports) > 0 {
			agent.LogRealEgress(logger, s.Knob, agent.KernelPassThroughDest, zap.Uints("ports", s.Ports))
		}
	}
}

// containerAddresses are the IPv4 and/or IPv6 addresses the container of an
// agent started with --is-docker is reached at (utils.GetContainerIPs); a test
// sets another.
var containerAddresses = utils.GetContainerIPs

func (h *Hooks) GetProxyInfo(ctx context.Context, opts config.Agent, cfg agent.HookCfg) (structs.ProxyInfo, error) {
	info, _, _, err := h.getProxyInfoWithOptionalV6(ctx, opts, cfg)
	return info, err
}

func (h *Hooks) getProxyInfoWithOptionalV6(ctx context.Context, opts config.Agent, cfg agent.HookCfg) (structs.ProxyInfo, [4]uint32, bool, error) {
	port := opts.ProxyPort
	if cfg.Port != 0 {
		port = cfg.Port
	}

	// Use 127.0.0.1 for native mode and hostNetwork sidecars (where every
	// redirected app shares the agent's network namespace). On non-Docker
	// hosts, start with ::ffff:127.0.0.1 as a safe fallback until Proxy
	// confirms [::1] actually bound (SetProxyOptionalV6), which promotes
	// proxy_info.ip6 to native ::1. hostNetwork sidecars and DaemonSet agents
	// keep their existing IPv4-mapped behaviour unchanged.
	if !opts.IsDocker || (bindaddr.HostNetworkEnabled() && os.Getenv("KEPLOY_DAEMONSET_ENABLED") != "true") {
		proxyIP, err := IPv4ToUint32("127.0.0.1")
		if err != nil {
			return structs.ProxyInfo{}, [4]uint32{}, false, err
		}

		var proxyIPv6 [4]uint32
		if opts.EnableIPv6Redirect || cfg.Port != 0 {
			proxyIPv6, err = ToIPv4MappedIPv6("127.0.0.1")
			if err != nil {
				return structs.ProxyInfo{}, [4]uint32{}, false, err
			}
		}

		proxyInfo := structs.ProxyInfo{
			IP4:  proxyIP,
			IP6:  proxyIPv6,
			Port: port,
		}
		hasOpt6 := !opts.IsDocker && !bindaddr.HostNetworkEnabled() && os.Getenv("KEPLOY_DAEMONSET_ENABLED") != "true" && (opts.EnableIPv6Redirect || cfg.Port != 0)
		var opt6 [4]uint32
		if hasOpt6 {
			opt6 = [4]uint32{0, 0, 0, 1}
		}
		return proxyInfo, opt6, hasOpt6, nil
	}
	isDaemonSet := os.Getenv("KEPLOY_DAEMONSET_ENABLED") == "true"
	containerIP4, containerIP6, err := containerAddresses()
	if err != nil {
		return structs.ProxyInfo{}, [4]uint32{}, false, err
	}
	if containerIP4 == nil {
		return ipv6OnlyProxyInfo(containerIP6, port), [4]uint32{}, false, nil
	}
	AgentIP := containerIP4.String()
	ipv4, err := IPv4ToUint32(AgentIP)
	if err != nil {
		return structs.ProxyInfo{}, [4]uint32{}, false, err
	}

	// Start with IPv4-mapped IPv6 (identical to main) so a dual-stack
	// container whose IPv6 address is tentative or fails DAD (EADDRNOTAVAIL)
	// still starts cleanly on IPv4. When the container has a native IPv6
	// address (and is neither DaemonSet nor hostNetwork), offer it as an
	// optional bind target and promote it via SetProxyOptionalV6(true) only
	// after the listener actually binds it.
	ipv6, err := ToIPv4MappedIPv6(AgentIP)
	if err != nil {
		return structs.ProxyInfo{}, [4]uint32{}, false, fmt.Errorf("failed to convert ipv4:%v to ipv4 mapped ipv6 in docker env:%v", ipv4, err)
	}
	h.logger.Debug(fmt.Sprintf("IPv4-mapped IPv6 for %s is: %08x:%08x:%08x:%08x\n", AgentIP, ipv6[0], ipv6[1], ipv6[2], ipv6[3]))

	var opt6 [4]uint32
	hasOpt6 := false
	if containerIP6 != nil && !isDaemonSet && !bindaddr.HostNetworkEnabled() {
		opt6 = nativeIPv6Words(containerIP6)
		hasOpt6 = true
		h.logger.Debug(fmt.Sprintf("Optional native IPv6 for dual-stack container is %s (%08x:%08x:%08x:%08x)\n", containerIP6.String(), opt6[0], opt6[1], opt6[2], opt6[3]))
	}

	proxyInfo := structs.ProxyInfo{
		IP4:  ipv4,
		IP6:  ipv6,
		Port: port,
	}

	return proxyInfo, opt6, hasOpt6, nil
}

// nativeIPv6Words converts an IPv6 address to 4 host-order uint32 words, as
// ToIPv4MappedIPv6 gives them: the BPF programs turn each word to network order
// as they rewrite the destination.
func nativeIPv6Words(ip net.IP) [4]uint32 {
	b := ip.To16()
	var ip6 [4]uint32
	for i := range ip6 {
		ip6[i] = binary.BigEndian.Uint32(b[4*i:])
	}
	return ip6
}

// ipv6OnlyProxyInfo is where an agent started with --is-docker whose container
// has no IPv4 address but loopback's (a single-stack IPv6 Pod) has the kernel
// send the applications' connections: an IPv6 one to the container's own IPv6
// address ip, as it is, and an IPv4 one to loopback. The applications share
// the agent's network namespace (a Pod's containers do, and docker runs the
// application in the agent container's), where loopback reaches the proxy;
// and on a network with no IPv4 no other IPv4 address could.
func ipv6OnlyProxyInfo(ip net.IP, port uint32) structs.ProxyInfo {
	return structs.ProxyInfo{
		IP4:  0x7f000001, // 127.0.0.1
		IP6:  nativeIPv6Words(ip),
		Port: port,
	}
}

// IPv4ToUint32 converts a string representation of an IPv4 address to a 32-bit integer.
func IPv4ToUint32(ipStr string) (uint32, error) {
	ipAddr := net.ParseIP(ipStr)
	if ipAddr != nil {
		ipAddr = ipAddr.To4()
		if ipAddr != nil {
			return binary.BigEndian.Uint32(ipAddr), nil
		}
		return 0, errors.New("not a valid IPv4 address")
	}
	return 0, errors.New("failed to parse IP address")
}

// ToIPv4MappedIPv6 converts an IPv4 address to an IPv4-mapped IPv6 address.
func ToIPv4MappedIPv6(ipv4 string) ([4]uint32, error) {
	var result [4]uint32

	// Parse the input IPv4 address
	ip := net.ParseIP(ipv4)
	if ip == nil {
		return result, errors.New("invalid IPv4 address")
	}

	// Check if the input is an IPv4 address
	ip = ip.To4()
	if ip == nil {
		return result, errors.New("not a valid IPv4 address")
	}

	// Convert IPv4 address to IPv4-mapped IPv6 address
	// IPv4-mapped IPv6 address is ::ffff:a.b.c.d
	ipv6 := "::ffff:" + ipv4

	// Parse the resulting IPv6 address
	ip6 := net.ParseIP(ipv6)
	if ip6 == nil {
		return result, errors.New("failed to parse IPv4-mapped IPv6 address")
	}

	// Convert the IPv6 address to a 16-byte representation
	ip6Bytes := ip6.To16()
	if ip6Bytes == nil {
		return result, errors.New("failed to convert IPv6 address to bytes")
	}

	// Populate the result array
	for i := 0; i < 4; i++ {
		result[i] = uint32(ip6Bytes[i*4])<<24 | uint32(ip6Bytes[i*4+1])<<16 | uint32(ip6Bytes[i*4+2])<<8 | uint32(ip6Bytes[i*4+3])
	}

	return result, nil
}

// SetProxyPorts tells the loaded hooks that the proxy listens on proxyPort and
// its DNS server on dnsPort (agent.ProxyPortsSetter): the agent info Load
// sent, sent again with those ports. Load's redirect to the proxy goes to
// GetProxyInfo's port, the proxy's own unless a port override is set; the
// agent moves no port where one is.
func (h *Hooks) SetProxyPorts(proxyPort, dnsPort uint32) error {
	h.agentInfoMu.Lock()
	defer h.agentInfoMu.Unlock()
	if !h.agentInfoSent {
		return errors.New("the hooks have sent the kernel no agent info: they are not loaded")
	}
	info := h.agentInfo
	info.Proxy.Port = proxyPort
	if info.Flags&structs.FlagObserveOnly != 0 {
		info.DNSPort = -1
	} else {
		info.DNSPort = int32(dnsPort)
	}
	return h.sendAgentInfoLocked(info)
}

// SetProxyOptionalV6 publishes the optional native IPv6 address (::1 on
// non-Docker hosts, or the container's native IPv6 address in dual-stack
// containers) into keploy_agent_registration_map once the proxy listener
// actually bound it, or keeps the IPv4-mapped fallback if IPv6 bind was
// unavailable. No-op when no optional native IPv6 target was requested.
func (h *Hooks) SetProxyOptionalV6(bound bool) error {
	h.agentInfoMu.Lock()
	defer h.agentInfoMu.Unlock()
	if !h.hasOptionalV6 {
		return nil
	}
	target := h.fallbackMappedV6
	if bound {
		target = h.optionalNativeV6
	}
	if h.agentInfoSent {
		info := h.agentInfo
		info.Proxy.IP6 = target
		if err := h.sendAgentInfoLocked(info); err != nil {
			return err
		}
	}
	h.hasOptionalV6 = bound
	h.proxyIP6 = target
	return nil
}

// attachSetsockopt attaches k_setsockopt (cgroup/setsockopt) to record
// IPV6_V6ONLY per socket so k_connect6 never rewrites a v6-only socket's native
// IPv6 connect to a v4-mapped proxy target.
//
// In observe-only mode (agent.IsObserveOnly()) k_connect6 returns before ever
// reading sock_v6only_map, so the attach is skipped completely. In classic
// redirect mode, an attach refusal (for example EPERM when another tool holds
// cgroup/setsockopt without BPF_F_ALLOW_MULTI) is logged as a warning and the
// agent continues as on main (empty sock_v6only_map; native IPv6 targets work
// without it).
func (h *Hooks) attachSetsockopt(cGroupPath string, objs bpfObjects, attach func(link.CgroupOptions) (link.Link, error)) error {
	if agent.IsObserveOnly() {
		h.logger.Info("observe-only mode: skipping setsockopt cgroup hook")
		return nil
	}
	so, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupSetsockopt,
		Program: objs.K_setsockopt,
	})
	if err != nil {
		h.logger.Warn("failed to attach the setsockopt cgroup hook (continuing without IPV6_V6ONLY socket tracking)", zap.Error(err))
		return nil
	}
	h.setsockopt = so
	return nil
}

// attachDNSHooks attaches the cgroup hooks that redirect and SNAT unconnected
// UDP DNS traffic and grant per-datagram/TCP DNS credits (udp4/6 sendmsg and
// recvmsg, plus dns_egress). In observe-only mode (agent.IsObserveOnly()) none
// of these hooks are needed — DNS traffic must pass through directly to the
// upstream resolver — so all five attaches are skipped.
func (h *Hooks) attachDNSHooks(cGroupPath string, objs bpfObjects, attach func(link.CgroupOptions) (link.Link, error)) error {
	if agent.IsObserveOnly() {
		h.logger.Info("observe-only mode: skipping DNS redirect cgroup hooks (udp4/6 sendmsg/recvmsg, dns_egress)")
		return nil
	}

	udp4, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupUDP4Sendmsg,
		Program: objs.K_udp4Sendmsg,
	})
	if err != nil {
		h.logger.Error("failed to attach the udp4 sendmsg cgroup hook (unconnected UDP DNS won't be intercepted)", zap.Error(err))
	} else {
		h.udp4Sendmsg = udp4
	}

	// Partner to udp4_sendmsg: rewrites the source of the DNS reply back to
	// the original nameserver address. Attach is non-fatal on purpose if the
	// host kernel refuses cgroup/recvmsg4 (available since kernel 5.2).
	udp4Recv, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupUDP4Recvmsg,
		Program: objs.K_udp4Recvmsg,
	})
	if err != nil {
		h.logger.Warn("failed to attach the udp4 recvmsg cgroup hook (strict DNS clients may fail with EAI_AGAIN, other clients unaffected)", zap.Error(err))
	} else {
		h.udp4Recvmsg = udp4Recv
	}

	udp6, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupUDP6Sendmsg,
		Program: objs.K_udp6Sendmsg,
	})
	if err != nil {
		h.logger.Error("failed to attach the udp6 sendmsg cgroup hook (unconnected UDP DNS won't be intercepted)", zap.Error(err))
	} else {
		h.udp6Sendmsg = udp6
	}

	udp6Recv, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupUDP6Recvmsg,
		Program: objs.K_udp6Recvmsg,
	})
	if err != nil {
		h.logger.Warn("failed to attach the udp6 recvmsg cgroup hook (strict DNS clients may fail with EAI_AGAIN, other clients unaffected)", zap.Error(err))
	} else {
		h.udp6Recvmsg = udp6Recv
	}

	dnsEg, err := attach(link.CgroupOptions{
		Path:    cGroupPath,
		Attach:  ebpf.AttachCGroupInetEgress,
		Program: objs.K_dnsEgress,
	})
	if err != nil {
		utils.LogError(h.logger, err, "failed to attach the DNS egress credit cgroup hook")
		return err
	}
	h.dnsEgress = dnsEg
	return nil
}
