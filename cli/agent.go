package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/neterr"
	kdocker "go.keploy.io/server/v3/pkg/platform/docker"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	klog "go.keploy.io/server/v3/utils/log"
	"go.keploy.io/server/v3/utils/plaintcp"
	"go.uber.org/zap"
)

// isDaemonSetAgent reports whether this agent process is running as a per-node
// Kubernetes DaemonSet. In that deployment the control-plane HTTP server has no
// consumers (see the call site in Agent), so it must not be bound.
//
// The signal is the KEPLOY_DAEMONSET_ENABLED env var that the k8s-proxy Helm
// chart's DaemonSet spec sets to "true". It is read straight from the
// environment — the same source pkg/agent/hooks/linux/hooks.go already keys off
// — so the OSS agent needs no dependency on the enterprise DaemonSet config
// (whose `daemonsetenv` helper lives in a different module).
//
// Accept ONLY the exact string "true", matching the canonical gate in
// k8s-proxy's daemonsetenv package and pkg/agent/hooks/linux/hooks.go. Every
// DaemonSet gate must agree on the truthy set: if this one alone also honoured
// "1", a KEPLOY_DAEMONSET_ENABLED=1 pod would skip this server bind while
// k8s-proxy (still seeing sidecar mode) polls the now-unbound agent port. The
// chart always sets "true", so this is strictness for cross-component
// consistency, not a live path.
func isDaemonSetAgent() bool {
	return os.Getenv("KEPLOY_DAEMONSET_ENABLED") == "true"
}

// newAgentRouter builds the control-plane router with every route behind the
// token guard. The guard goes in before any route is registered: the control
// plane streams live TLS session keys and captured traffic and accepts
// session-mutating POSTs, and loopback is not a privilege boundary — other
// local users, neighbouring containers, and the application under test (which
// shares the agent's network namespace) can all reach it.
//
// An error means the agent has no token it can enforce (none was handed to
// it, or one was that it cannot read) and no explicit opt-out, and must not
// start; see routes.Guard.
//
// A DaemonSet agent never serves this router (see the gate in Agent), so it
// neither consumes a token nor says anything about one: telling every node's
// log that a server it never starts has no token would be a false alarm. Its
// guard, with no token, would answer /agent/health and nothing else.
func newAgentRouter(logger *zap.Logger, a agent.Service, tokenFile string, isDocker, daemonSet bool) (chi.Router, error) {
	guard := routes.Authenticate(logger, "")
	if !daemonSet {
		g, err := routes.Guard(logger, tokenFile, isDocker)
		if err != nil {
			return nil, err
		}
		guard = g
	}
	router := chi.NewRouter()
	router.Use(guard)
	routes.ActiveHooks.New(router, a, logger)
	return router, nil
}

func init() {
	Register("agent", Agent)
}

// agentFailed separates an agent that died from the ways a healthy one ends.
// Setup returns nil when the process is stopped before the agent announced its
// port, and context.Canceled when a serving agent is stopped (SIGTERM from the
// CLI, docker stop, the kubelet); an error that arrives while the root context
// is already cancelled is teardown, not the agent failing. Reading any of
// those as a failure would turn every clean stop into a crash.
func agentFailed(ctx context.Context, err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil
}

// containerTeardownProgressFile is where a containerised agent reports its
// teardown (kdocker.AgentTeardownProgressFile). A variable only so that a test
// running the agent command in-process points it at its own directory, not
// at a path every process on the host shares.
var containerTeardownProgressFile = kdocker.AgentTeardownProgressFile

// containerBootProgressFile is where a containerised agent reports its start
// (kdocker.AgentBootProgressFile), a variable for the same reason.
var containerBootProgressFile = kdocker.AgentBootProgressFile

// startAgentServer is routes.StartAgentServer; overridden in tests to exercise
// shutdown join behaviour without waiting for the full production server timeout.
var startAgentServer = routes.StartAgentServer

// agentServerJoinSlack grants a small scheduling cushion beyond
// routes.ServerShutdownBound() so a drain finishing right at StartAgentServer's
// own deadline is never abandoned prematurely while keeping the default total
// (26.75s) below Kubernetes's default 30s terminationGracePeriodSeconds.
const agentServerJoinSlack = 1 * time.Second

// agentServerJoinTimeout returns the maximum time the agent command waits for
// the HTTP server goroutine to finish shutting down after its context is
// cancelled. A variable so tests can exercise the timeout bound promptly.
var agentServerJoinTimeout = func() time.Duration {
	return routes.ServerShutdownBound() + agentServerJoinSlack
}

// waitForAgentServer waits for serverDone to close, bounded by timeout
// measured from cancelAt (the instant serverCtx was cancelled, or now if
// serverCtx had not been cancelled before Setup returned). Anchoring the
// deadline to cancelAt prevents Setup teardown time and the server join wait
// from stacking past the pod's termination grace period.
func waitForAgentServer(logger *zap.Logger, serverDone <-chan struct{}, cancelAt time.Time, timeout time.Duration) bool {
	select {
	case <-serverDone:
		return true
	default:
	}
	if timeout < 0 {
		timeout = 0
	}
	if wait := time.Until(cancelAt.Add(timeout)); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-serverDone:
			return true
		case <-timer.C:
		}
	}
	select {
	case <-serverDone:
		return true
	default:
	}
	logger.Warn("agent HTTP server did not finish shutting down within timeout; continuing exit",
		zap.Duration("timeout", timeout))
	return false
}

// reportBoot has the agent report its start's progress, for the CLI that waits
// for it to be ready: it gives up on an agent's start only once that has
// stopped making progress, and fails it at once on a failure the agent
// reports (utils.FailBoot) (utils.ReportBootProgress). The ERRORs the agent
// logs while it starts go in the report as detail, until the start is over
// (utils.BootOver). A native agent writes next to its teardown progress file
// (--teardown-progress-file, flagPath, checked as that is); a containerised
// one into its own container (containerBootProgressFile).
func reportBoot(ctx context.Context, logger *zap.Logger, flagPath string, isDocker bool) {
	klog.ObserveErrors(utils.NoteBootError)
	go func() {
		select {
		case <-utils.BootOver():
		case <-ctx.Done():
		}
		klog.ObserveErrors(nil)
	}()
	utils.BootStep("the agent's process runs")
	switch {
	case flagPath != "":
		if err := utils.ReportBootProgressTo(ctx, logger, flagPath); err != nil {
			logger.Debug("not reporting the agent's start's progress: the CLI that waits for it gives its process a minute of runnable time to make its first report", zap.Error(err))
		}
	case isDocker:
		utils.ReportBootProgress(ctx, logger, containerBootProgressFile)
	}
}

// reportTeardown has the agent report its teardown's progress, for the CLI
// that stops it: it kills a stopping agent only once that has stopped making
// progress (utils.ReportTeardownProgress). A native agent is told where
// (--teardown-progress-file, flagPath), and that path is checked before the
// agent, root under sudo, writes there; a containerised one writes into its
// own container (containerTeardownProgressFile), where the CLI reads it
// back.
func reportTeardown(ctx context.Context, logger *zap.Logger, flagPath string, isDocker bool) {
	switch {
	case flagPath != "":
		if err := utils.ReportTeardownProgressTo(ctx, logger, flagPath); err != nil {
			logger.Warn("not reporting the agent's teardown progress: the CLI that stops it will wait for it to exit however long it takes", zap.Error(err))
		}
	case isDocker:
		utils.ReportTeardownProgress(ctx, logger, containerTeardownProgressFile)
	}
}

// startedByClient reports whether a keploy client started this agent: the
// launcher passes its own pid as --client-pid (pkg/platform/http and
// pkg/platform/docker). An agent no client started has none: the flag's 0,
// which GetUint32 also returns for a command built without the flag.
func startedByClient(cmd *cobra.Command) bool {
	pid, _ := cmd.Flags().GetUint32("client-pid")
	return pid > 0
}

// agentPreBindsProxyPorts reports whether this native agent binds and holds
// its proxy TCP listener and DNS UDP+TCP sockets before constructing its hooks.
// On macOS and Windows the native hooks copy their proxy/DNS ports when
// constructed and cannot update them afterwards; binding and holding the real
// sockets here eliminates any check-then-bind window between CLI port
// selection and Proxy.StartProxy. On Linux, hooks implement ProxyPortsSetter
// and the proxy moves ports during StartProxy; a Docker agent runs on Linux
// inside its container. Overridden in tests.
var agentPreBindsProxyPorts = func(isDocker bool) bool {
	return !isDocker && runtime.GOOS != "linux"
}

// readYAMLAgentPorts reads proxyPort and dnsPort, for a hand-run `keploy
// agent` that omitted --proxy-port or --dns-port, from the config the CLI
// reads in PreProcessFlags, so PreBindPorts binds the configured ports rather
// than the flag defaults before Validate runs: keploy.yaml or keploy.yml in
// --config-path (loader.Find, the same file and order), read bounded
// (loader.Read: a regular file of at most loader.MaxConfigBytes, so a FIFO or
// an oversized file is refused at once, never blocked on or read whole), with
// the folder's <dir>.keploy.yml override merged over it, as PreProcessFlags
// does. A file it cannot read names no port: Validate reads the same files
// next and says why.
func readYAMLAgentPorts(cmd *cobra.Command) (proxyPort, dnsPort uint32) {
	cfgPath := "."
	if f := cmd.Flags().Lookup("config-path"); f != nil && f.Value.String() != "" {
		cfgPath = f.Value.String()
	}
	if abs, err := utils.GetAbsPath(cfgPath); err == nil {
		cfgPath = abs
	}
	file := loader.Find(cfgPath)
	if file == "" {
		return 0, 0
	}
	v := viper.New()
	v.SetConfigType("yml")
	if err := loader.Read(v, file); err != nil {
		return 0, 0
	}
	if lastDir, err := utils.GetLastDirectory(); err == nil {
		if appDir, err := os.Getwd(); err == nil {
			override := filepath.Join(appDir, lastDir+".keploy.yml")
			if _, err := os.Stat(override); err == nil {
				if err := loader.Merge(v, override); err != nil {
					return 0, 0
				}
			}
		}
	}
	return v.GetUint32("proxyPort"), v.GetUint32("dnsPort")
}

// preBindAgentListener binds and holds the native agent's loopback HTTP
// control-plane listener right at agent startup (before SetupCA, proxy bind,
// and eBPF hook load). Holding the live socket closes the multi-second window
// between CLI port selection and StartAgentServer where a concurrent run could
// claim the same port. If desiredPort is 0 or already taken (EADDRINUSE or
// excluded), it atomically binds a free port via utils.BindFreePort and holds
// it open, logging the move.
func preBindAgentListener(ctx context.Context, logger *zap.Logger, desiredPort uint32, exclude ...uint32) (net.Listener, uint32, error) {
	if desiredPort != 0 && !slices.Contains(exclude, desiredPort) {
		ln, err := plaintcp.Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", desiredPort))
		if err == nil {
			return ln, desiredPort, nil
		}
		if !neterr.IsAddrInUse(err) && !neterr.IsBindExcluded(err) {
			return nil, 0, fmt.Errorf("bind agent HTTP port %d: %w", desiredPort, err)
		}
		exclude = append(exclude, desiredPort)
	}
	var boundLn net.Listener
	boundPort, err := utils.BindFreePort(func(port uint32) error {
		ln, lerr := plaintcp.Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if lerr != nil {
			return lerr
		}
		boundLn = ln
		return nil
	}, exclude...)
	if err != nil {
		return nil, 0, fmt.Errorf("bind free agent HTTP port: %w", err)
	}
	if desiredPort != 0 && boundPort != desiredPort && logger != nil {
		logger.Warn("the agent HTTP server's port is taken; listening on another port instead",
			zap.Uint32("requested_port", desiredPort),
			zap.Uint32("port", boundPort))
	}
	return boundLn, boundPort, nil
}

func Agent(ctx context.Context, logger *zap.Logger, conf *config.Config, serviceFactory ServiceFactory, cmdConfigurator CmdConfigurator) *cobra.Command {
	// preBound holds the proxy TCP listener and DNS UDP+TCP sockets bound in
	// PreRunE (before cmdConfigurator.Validate writes flags into the provider's
	// config) and handed to Proxy.StartProxy in RunE via context. Because
	// cli.Root constructs a separate conf from the provider's config, updating
	// the cobra flags before Validate is what propagates the bound ports to
	// every ServiceFactory (OSS and enterprise) before hooks are constructed.
	var (
		preBound        *proxy.PreBoundSockets
		preBindErr      error
		preBoundAgentLn net.Listener
		preBindAgentErr error
	)
	ensurePreBoundAgentListener := func(cmd *cobra.Command) error {
		if preBoundAgentLn != nil {
			return nil
		}
		isDocker, _ := cmd.Flags().GetBool("is-docker")
		if isDocker || isDaemonSetAgent() || !startedByClient(cmd) {
			return nil
		}
		desiredPort, aErr := cmd.Flags().GetUint32("port")
		if aErr != nil && conf != nil {
			desiredPort = conf.Agent.AgentPort
		}
		proxyChanged := cmd.Flags().Changed("proxy-port")
		dnsChanged := cmd.Flags().Changed("dns-port")
		proxyPort, _ := cmd.Flags().GetUint32("proxy-port")
		dnsPort, _ := cmd.Flags().GetUint32("dns-port")
		if !proxyChanged || !dnsChanged {
			yamlProxy, yamlDNS := readYAMLAgentPorts(cmd)
			if !proxyChanged && yamlProxy != 0 {
				proxyPort = yamlProxy
			}
			if !dnsChanged && yamlDNS != 0 {
				dnsPort = yamlDNS
			}
		}
		var exclude []uint32
		if proxyPort != 0 {
			exclude = append(exclude, proxyPort)
		}
		if dnsPort != 0 {
			exclude = append(exclude, dnsPort)
		}
		ln, actualPort, err := preBindAgentListener(ctx, logger, desiredPort, exclude...)
		if err != nil {
			return err
		}
		if cmd.Flags().Lookup("port") != nil {
			if cur, err := cmd.Flags().GetUint32("port"); err != nil || cur != actualPort {
				_ = cmd.Flags().Set("port", strconv.FormatUint(uint64(actualPort), 10))
			}
		}
		if conf != nil {
			conf.Agent.AgentPort = actualPort
		}
		utils.SetBootAgentPort(actualPort)
		preBoundAgentLn = ln
		return nil
	}
	ensurePreBound := func(cmd *cobra.Command) error {
		if preBound != nil {
			return nil
		}
		isDocker, _ := cmd.Flags().GetBool("is-docker")
		if !agentPreBindsProxyPorts(isDocker) || isDaemonSetAgent() || coreAgent.EbpfProxyPortOverride != 0 {
			return nil
		}
		proxyChanged := cmd.Flags().Changed("proxy-port")
		dnsChanged := cmd.Flags().Changed("dns-port")
		desiredProxy, pErr := cmd.Flags().GetUint32("proxy-port")
		if pErr != nil && conf != nil {
			desiredProxy = conf.Agent.ProxyPort
			if desiredProxy == 0 {
				desiredProxy = conf.ProxyPort
			}
		}
		desiredDNS, dErr := cmd.Flags().GetUint32("dns-port")
		if dErr != nil && conf != nil {
			desiredDNS = conf.Agent.DnsPort
			if desiredDNS == 0 {
				desiredDNS = conf.DNSPort
			}
		}
		if !proxyChanged || !dnsChanged {
			yamlProxy, yamlDNS := readYAMLAgentPorts(cmd)
			if !proxyChanged && yamlProxy != 0 {
				desiredProxy = yamlProxy
			}
			if !dnsChanged && yamlDNS != 0 {
				desiredDNS = yamlDNS
			}
		}
		agentPort, aErr := cmd.Flags().GetUint32("port")
		if aErr != nil && conf != nil {
			agentPort = conf.Agent.AgentPort
		}
		pb, err := proxy.PreBindPorts(ctx, logger, desiredProxy, desiredDNS, agentPort, coreAgent.SkipProxyListener)
		if err != nil {
			return err
		}
		if cmd.Flags().Lookup("proxy-port") != nil {
			if cur, err := cmd.Flags().GetUint32("proxy-port"); err != nil || cur != pb.ProxyPort {
				_ = cmd.Flags().Set("proxy-port", strconv.FormatUint(uint64(pb.ProxyPort), 10))
			}
		}
		if cmd.Flags().Lookup("dns-port") != nil {
			if cur, err := cmd.Flags().GetUint32("dns-port"); err != nil || cur != pb.DNSPort {
				_ = cmd.Flags().Set("dns-port", strconv.FormatUint(uint64(pb.DNSPort), 10))
			}
		}
		if conf != nil {
			conf.ProxyPort = pb.ProxyPort
			conf.Agent.ProxyPort = pb.ProxyPort
			conf.DNSPort = pb.DNSPort
			conf.Agent.DnsPort = pb.DNSPort
		}
		preBound = pb
		return nil
	}

	var cmd = &cobra.Command{
		Use:   "agent",
		Short: "starts keploy agent for hooking and starting proxy",
		// Hidden: true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			// An agent a keploy client started takes a hang-up as that
			// client does since NewCtx heard one: as a stop, which waits
			// while the client drains its streams (utils.SetSignalHold).
			// The client owns its lifetime: it stops the agent. If the
			// client dies, a native agent's watchdog ends that wait
			// (watchParentProcess); a docker agent has no watchdog, and
			// its wait ends when the dead client's streams drop.
			// The hang-up is the client's too: it reaches an agent sudo runs
			// on its own PTY (sudo's use_pty, the default since sudo
			// 1.9.14, and in Debian's and Ubuntu's sudoers before it) at
			// the agent's first write after the client's terminal hung up,
			// when the client is already ending its recording, and killed
			// it part way through the end.
			//
			// One no client started (a Kubernetes agent under the
			// enterprise self-update supervisor, one run by hand) dies of
			// a hang-up, as it did before NewCtx made one stop keploy
			// gracefully: see utils.DieOnHangup. Neither, once it is
			// shutting down: see utils.IgnoreHangupOnceStopping.
			if !startedByClient(cmd) {
				utils.DieOnHangup()
			} else {
				// A native agent's client hands it pipes for its stdout and
				// stderr and reads them while it lives (a tee keeps the
				// agent's last lines, which say why an agent that exits
				// before it is ready did). If the client dies, the agent's
				// watchdog ends it, and a write to the pipe no one reads
				// any more must not kill it part way through that end.
				utils.SurviveClosedConsole()
			}
			utils.IgnoreHangupOnceStopping(ctx)
			// The CLI's forced stop of an agent it may not signal itself
			// (sudo's): see utils.DieOnEscalation.
			utils.DieOnEscalation(ctx)
			if err := ensurePreBoundAgentListener(cmd); err != nil {
				preBindAgentErr = err
				return nil
			}
			if err := ensurePreBound(cmd); err != nil {
				preBindErr = err
				return nil
			}
			if err := cmdConfigurator.Validate(ctx, cmd); err != nil {
				if preBoundAgentLn != nil {
					_ = preBoundAgentLn.Close()
					preBoundAgentLn = nil
				}
				if preBound != nil {
					preBound.CloseUnused()
					preBound = nil
				}
				return err
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Every failure below arms a non-zero exit and returns nil: the
			// failure is already logged, and a returned error would have cobra
			// print usage on top of it. What must not happen is what used to:
			// `return nil` alone, so an agent that could not start exited 0 --
			// and the CLI that launched it, docker, and the kubelet all read
			// that as a clean finish.
			clientPID, cpErr := cmd.Flags().GetUint32("client-pid")
			isDocker, dockErr := cmd.Flags().GetBool("is-docker")
			progressFile, pfErr := cmd.Flags().GetString("teardown-progress-file")
			if pfErr != nil {
				logger.Debug("could not read the teardown-progress-file flag", zap.Error(pfErr))
			}
			reportTeardown(ctx, logger, progressFile, isDocker)
			reportBoot(ctx, logger, progressFile, isDocker)
			// An agent whose start failed exits once its report of why is
			// written, for the CLI that waits for it. Only the boot reporter
			// is waited for, not stopped with the teardown reporter
			// (utils.StopTeardownReporting, tests only): that one reports what
			// main tears down after this command has returned, through to
			// utils.MarkDetachDone, and the CLI that stops the agent judges it.
			defer utils.AwaitBootReport(utils.BootReportWait)

			daemonSet := isDaemonSetAgent()
			runCtx := ctx
			if preBindAgentErr == nil && preBoundAgentLn == nil {
				preBindAgentErr = ensurePreBoundAgentListener(cmd)
			}
			if preBindAgentErr != nil {
				utils.LogError(logger, preBindAgentErr, "failed to bind agent HTTP port")
				utils.FailBoot(preBindAgentErr)
				utils.SetExitCodeOnce(utils.ExitCodeFor(preBindAgentErr))
				return nil
			}
			agentLn := preBoundAgentLn
			preBoundAgentLn = nil
			closeAgentLn := func() {
				if agentLn != nil {
					_ = agentLn.Close()
					agentLn = nil
				}
			}
			defer closeAgentLn()

			if preBindErr == nil && preBound == nil {
				preBindErr = ensurePreBound(cmd)
			}
			if preBindErr != nil {
				utils.LogError(logger, preBindErr, "failed to bind proxy and DNS ports")
				utils.FailBoot(preBindErr)
				utils.SetExitCodeOnce(utils.ExitCodeFor(preBindErr))
				return nil
			}
			if preBound != nil {
				pb := preBound
				preBound = nil
				defer pb.CloseUnused()
				runCtx = proxy.WithPreBoundSockets(runCtx, pb)
			}

			svc, err := serviceFactory.GetService(runCtx, cmd.Name())
			if err != nil {
				utils.LogError(logger, err, "failed to get service")
				utils.FailBoot(err)
				utils.SetExitCodeOnce(utils.ExitCodeFor(err))
				return nil
			}

			var a agent.Service
			var ok bool
			if a, ok = svc.(agent.Service); !ok {
				utils.LogError(logger, nil, "service doesn't satisfy agent service interface")
				utils.FailBoot(errors.New("service doesn't satisfy agent service interface"))
				utils.SetExitCodeOnce(utils.ExitKeployError)
				return nil
			}

			// Self-terminate (gracefully) if the parent keploy client dies
			// abnormally, so the agent never orphans and keeps eBPF hooks /
			// DNS / proxy+ingress ports alive that would hang the next run.
			// Read the flags directly so this never depends on config wiring.
			//
			// Skip it in docker mode: there the agent runs in its OWN
			// `docker run --rm` container (separate PID namespace), so
			// --client-pid is the *host* keploy PID and is not visible here —
			// kill(pid, 0) would return ESRCH and we'd self-terminate
			// immediately, breaking record/replay. The container's --rm
			// lifecycle bounds the agent in that mode instead.
			switch {
			case cpErr != nil || dockErr != nil:
				// A flag was renamed/removed or the command was built without
				// AddFlags. Don't guess — leave the watchdog off and say so,
				// rather than silently watching a zero PID.
				logger.Debug("could not read client-pid/is-docker flags; parent-death watchdog left disabled",
					zap.NamedError("clientPidErr", cpErr), zap.NamedError("isDockerErr", dockErr))
			case isDocker:
				logger.Debug("parent-death watchdog disabled in docker mode (separate PID namespace; --rm bounds the container)")
			default:
				watchParentProcess(runCtx, logger, int(clientPID))
			}

			startAgentCh := make(chan int)
			// Read directly, like client-pid above, so this never depends on
			// config wiring. An unreadable flag is not a reason to refuse to
			// start: it means no launcher passed a file, and the environment
			// is consulted instead.
			tokenFile, tfErr := cmd.Flags().GetString("token-file")
			if tfErr != nil {
				logger.Debug("could not read the token-file flag", zap.Error(tfErr))
			}
			router, err := newAgentRouter(logger, a, tokenFile, isDocker, daemonSet)
			if err != nil {
				utils.LogError(logger, err, "refusing to start the agent")
				utils.FailBoot(fmt.Errorf("refusing to start the agent: %w", err))
				utils.SetExitCodeOnce(utils.ExitKeployError)
				return nil
			}
			// A recording's client owns this agent's lifetime. A stop signal,
			// often the same one the client got (`pkill -INT keploy`, a
			// container stop), waits while the client still holds open a
			// frame stream it drains after the stop
			// (models.DrainsAfterStopHeader): the client is draining what this
			// agent captured before the stop, and stops the agent once it has
			// (POST /agent/stop). A client that dies drops its streams, and
			// the parent-death watchdog above ends a native agent's stop that
			// still holds for it (endForGoneClient). A
			// repeated signal does not cut this short: it may be the first
			// again, as the sudo that runs the agent hands it on
			// (utils.SetSignalHold). The user's second Ctrl+C reaches the
			// client, whose drain then ends and closes the streams; a client
			// that must stop the agent regardless asks it over its API, or
			// escalates (utils.DieOnEscalation), and either ends this wait.
			//
			// An agent something else stops (docker compose, with the app's
			// project, also when the app exits on its own) is not stopped by
			// its client, and the client learns of the stop only from the
			// agent: its streams ask for that (models.DrainsOnAgentStopHeader).
			// While such a client holds a stream and this agent has something
			// for it to save, the stop says so to it (routes.AnnounceStop:
			// the client then drains the streams, and closes them) and waits
			// for it, as for a client that stops the agent itself.
			utils.SetSignalHold(routes.HoldStop(logger))
			producersDone := make(chan struct{})
			serverBaseCtx := routes.WithProducersDone(ctx, producersDone)
			if agentLn != nil {
				var closeUnused func()
				serverBaseCtx, closeUnused = routes.WithPreBoundListener(serverBaseCtx, agentLn)
				agentLn = nil
				defer closeUnused()
			}
			serverCtx, cancelServer := context.WithCancel(serverBaseCtx)
			var (
				cancelAtMu sync.Mutex
				cancelAt   time.Time
			)
			stopCancelStamp := context.AfterFunc(serverCtx, func() {
				cancelAtMu.Lock()
				if cancelAt.IsZero() {
					cancelAt = time.Now()
				}
				cancelAtMu.Unlock()
			})
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				select {
				case <-serverCtx.Done():
					logger.Info("context cancelled before agent http server could start")
					return
				case p := <-startAgentCh:
					// The hooks can take long without a step (enterprise
					// stages its shims here): a stage of the start
					// (utils.BeginBootWork). Their failure is the start's:
					// the agent lives on, without its server.
					endHooks := utils.BeginBootWork("the pre-server startup hooks")
					err := agent.SetupAgentHook.AfterSetup(serverCtx)
					endHooks()
					if err != nil {
						utils.LogError(logger, err, "failed to execute pre-server startup hooks")
						utils.FailBoot(fmt.Errorf("failed to execute the agent's pre-server startup hooks: %w", err))
						return
					}
					if serverCtx.Err() != nil {
						logger.Info("context cancelled before agent http server could start")
						return
					}
					// Kubernetes DaemonSet mode is push-based: the agent captures
					// traffic and pushes it to the k8s-proxy over an outbound
					// /ds/stream POST, and receives session control over an
					// outbound CRD/ConfigMap watch (or the agent-initiated dssync
					// gRPC stream). Nothing ever makes an INBOUND call to the
					// agent's control-plane HTTP server — that path is the
					// sidecar/pull deployment, driven by the local keploy CLI's
					// AgentClient. So binding the server here is dead weight in
					// DaemonSet mode, and because the DaemonSet runs with
					// hostNetwork the listener would otherwise sit on the
					// node's network namespace, answering /agent/health. Skip
					// it. We still receive on startAgentCh above so
					// Agent.Setup's unbuffered port handoff never blocks.
					if daemonSet {
						logger.Info("running as a Kubernetes DaemonSet agent; not starting the control-plane HTTP server (push architecture has no inbound HTTP consumers)")
						// Its start is over: no server to listen.
						utils.MarkBootReady()
						return
					}
					startAgentServer(serverCtx, logger, p, isDocker, router)
				}
			}()
			// Join the agent HTTP server goroutine before returning so active
			// unheld recording frame streams finish draining trailing captures
			// and writing their StreamEnd marker before the process exits.
			// Closing producersDone tells StartAgentServer that Setup has torn
			// down hooks and proxy so idle streams end after a brief quiet
			// window rather than waiting out the full pre-drain deadline;
			// cancelling serverCtx also unblocks the goroutine when Setup exits
			// early without ctx being cancelled. Run bpfsafety.GracefulShutdown
			// before waiting on the server drain so tracing links and grace
			// state always finalize immediately after Setup teardown.
			defer func() {
				close(producersDone)
				stopCancelStamp()
				cancelServer()
				if bpfsafety.HasActiveWork() {
					bpfsafety.GracefulShutdown(context.Background(), logger)
				}
				cancelAtMu.Lock()
				since := cancelAt
				cancelAtMu.Unlock()
				if since.IsZero() {
					since = time.Now()
				}
				waitForAgentServer(logger, serverDone, since, agentServerJoinTimeout())
			}()

			err = a.Setup(runCtx, startAgentCh)
			if err != nil {
				if !agentFailed(ctx, err) {
					// Stopped, not failed (agentFailed): Setup said so.
					return nil
				}
				utils.LogError(logger, err, "failed to setup agent")
				// Reported as its start's failure, unless it started: the
				// CLI that waits for it fails the start with it at once,
				// with the code it exits with.
				utils.FailBoot(err)
				// The specific code when the failure carries one: the CLI
				// that launched this agent reads it back as its own
				// (pkg/platform/http AgentClient.Setup), which is how a user
				// is told "grant privileges" apart from "mount tracefs".
				utils.SetExitCodeOnce(utils.ExitCodeFor(err))
				return nil
			}

			return nil
		},
	}

	err := cmdConfigurator.AddFlags(cmd)
	if err != nil {
		utils.LogError(logger, err, "failed to add record flags")
		return nil
	}

	cmd.AddCommand(agentCleanupCmd(ctx, logger))

	return cmd
}

func agentCleanupCmd(ctx context.Context, logger *zap.Logger) *cobra.Command {
	var hostBPFFS string
	cleanupCmd := &cobra.Command{
		Use:   "cleanup",
		Short: "safely reap exited Keploy grace directories and report idle trampoline anchors",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := bpfsafety.CleanupAnchors(ctx, logger, hostBPFFS); err != nil {
				utils.LogError(logger, err, "failed to clean up exited eBPF grace directories")
				utils.SetExitCodeOnce(utils.ExitKeployError)
				return nil
			}
			return nil
		},
	}
	cleanupCmd.Flags().StringVar(&hostBPFFS, "host-bpffs", "", "path to the host bpffs mount (defaults to /run/keploy/host-bpffs or /sys/fs/bpf)")
	return cleanupCmd
}
