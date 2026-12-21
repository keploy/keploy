package agent

import (
	"errors"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
)

// Pinnable is implemented by eBPF maps that support pinning to bpffs.
type Pinnable interface {
	Pin(fileName string) error
}

// EbpfLoadedHook is called after eBPF objects are loaded. The callback
// receives a lookup function that resolves map names to Pinnable references.
// Downstream builds use this to pin only the maps they need.
var EbpfLoadedHook func(getMap func(string) Pinnable) error

// EbpfProxyPortOverride can override the proxy port used in eBPF hook config.
var EbpfProxyPortOverride uint32

// SkipProxyListener disables the proxy TCP accept loop. When true, the
// proxy does not bind a port for outgoing traffic interception. DNS
// servers and session management still operate normally.
var SkipProxyListener bool

// AgentInfoCustomizer is called after the base AgentInfo has been
// populated but before it is written to the eBPF map. Downstream
// builds can use this to set the extensible Flags slot on AgentInfo,
// which the BPF cgroup hooks consume to branch their behavior.
//
// Registered callbacks MUST be side-effect-free and idempotent: IsObserveOnly
// probes the callback against a zero-valued AgentInfo multiple times during
// agent startup and health checks (e.g. Hooks.Load, Proxy.StartProxy, and
// Agent.BoundProxyPorts).
var AgentInfoCustomizer func(info *structs.AgentInfo)

// IsObserveOnly reports whether AgentInfoCustomizer sets structs.FlagObserveOnly.
// In observe-only (proxyless) mode the agent observes traffic via a separate
// transport without redirecting TCP, bind, or DNS traffic through the proxy:
// BPF hooks honour FlagObserveOnly, DNS redirect cgroup hooks are not attached
// (with AgentInfo.DNSPort forced to -1), and Proxy.StartProxy skips binding
// local DNS listeners and logging DNS takeover.
func IsObserveOnly() bool {
	fn := AgentInfoCustomizer
	if fn == nil {
		return false
	}
	var probe structs.AgentInfo
	fn(&probe)
	return probe.Flags&structs.FlagObserveOnly != 0
}

// InterceptPostgresSSLRequest controls whether the proxy itself
// responds to the Postgres SSLRequest preamble (by replying 'S' and
// upgrading to TLS). Disabled by default: the default keploy build
// may ship with a Postgres parser registered via
// pkg/agent/proxy/extraparsers.go (blank-imported by the
// setup-private-parsers composite action at CI time) that already
// handles the SSLRequest through the TLSUpgrader interface, and
// double-handling breaks that parser-driven flow.
//
// Scope when enabled: the flag covers both sides of the handshake.
//   - Client side: read SSLRequest, reply 'S', MITM TLS with the client.
//   - Upstream side: when the destination port is 5432, the proxy
//     dials plain TCP, writes the SSLRequest preamble, reads the
//     'S'/'N' response from the upstream Postgres server, and only
//     then upgrades the existing socket to TLS via tls.Client. This
//     is what a real Postgres server expects; tls.Dial directly on
//     5432 would be rejected by the server. Non-5432 destinations
//     still go through the plain tls.Dial path — if a downstream
//     deployment runs Postgres on a non-standard port, it needs to
//     either (a) accept direct TLS, or (b) register a Postgres parser
//     via the TLSUpgrader path.
//
// End-to-end MITM against a vanilla Postgres now works under this
// flag. A parser-driven TLSUpgrader, when one is registered, remains
// the richer option when you want protocol-aware mocking.
var InterceptPostgresSSLRequest bool

// ProxyHook allows an optional auxiliary proxy hook to run after proxy startup.
var ProxyHook AuxiliaryProxyHook

func RegisterProxyHook(h AuxiliaryProxyHook) {
	ProxyHook = h
}

// ErrMockRefused marks an error returned by a mock-admission callback
// (RegisterMockAdmission) when the agent refuses to ingest a mock. StoreMocks
// routes answer 422 Unprocessable Entity with {"mock", "code", "error"} when
// an error wraps it.
var ErrMockRefused = errors.New("mock refused")

// MockAdmissionError is a structured refusal produced by a mock-admission
// callback (RegisterMockAdmission) or wrapped around one by AdmitMock. It
// unwraps to ErrMockRefused and carries the mock name, machine-readable refusal
// code, and human-readable text for the 422 response body.
type MockAdmissionError struct {
	Mock string
	Code string
	Err  error
}

func (e *MockAdmissionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Code != "" {
		return e.Code
	}
	return ErrMockRefused.Error()
}

func (e *MockAdmissionError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrMockRefused, e.Err}
	}
	return []error{ErrMockRefused}
}

var mockAdmission atomic.Pointer[func(*models.Mock) error]

// RegisterMockAdmission registers fn to validate every mock the agent ingests
// through /storemocks and the batched /storemocks/batch routes. Passing nil
// clears any previously registered callback.
func RegisterMockAdmission(fn func(*models.Mock) error) {
	if fn == nil {
		mockAdmission.Store(nil)
		return
	}
	mockAdmission.Store(&fn)
}

// AdmitMock runs the registered mock-admission callback (RegisterMockAdmission)
// on m, if one is registered. Any non-nil error returned by the callback is
// returned as a *MockAdmissionError (wrapping ErrMockRefused) with Mock filled
// from m.Name when unset.
func AdmitMock(m *models.Mock) error {
	p := mockAdmission.Load()
	if p == nil || *p == nil {
		return nil
	}
	err := (*p)(m)
	if err == nil {
		return nil
	}
	mockName := ""
	if m != nil {
		mockName = m.Name
	}
	var adm *MockAdmissionError
	if errors.As(err, &adm) && adm != nil {
		out := *adm
		if out.Mock == "" {
			out.Mock = mockName
		}
		return &out
	}
	return &MockAdmissionError{
		Mock: mockName,
		Err:  err,
	}
}

// ActiveIncomingProxy is set when the active incoming proxy implementation is registered.
var ActiveIncomingProxy IncomingProxy

func RegisterIncomingProxy(ip IncomingProxy) {
	ActiveIncomingProxy = ip
}

type ExtraPassThroughPortsFn func() []uint

// ExtraPassThroughPortsHook allows external providers to append passthrough ports.
// It is called once, as the agent starts loading its hooks, and its ports go into
// the kernel's pass-through list before the user's bypassRules ports.
var ExtraPassThroughPortsHook ExtraPassThroughPortsFn

func RegisterExtraPassThroughPortsHook(h ExtraPassThroughPortsFn) {
	ExtraPassThroughPortsHook = h
}

// extraLossReporters are the capture-loss counts a downstream build adds to
// the agent's own (RegisterCaptureLossReporter), under extraLossMu, each with
// the token its unregister removes it by.
var (
	extraLossMu        sync.Mutex
	extraLossReporters []registeredLossReporter
	extraLossNext      uint64
)

type registeredLossReporter struct {
	r     CaptureLossReporter
	token uint64
}

// RegisterCaptureLossReporter adds r's counts to every read of the agent's
// capture losses, beside the proxy's and the hooks' own: a downstream build
// whose capture neither of them sees (one of its own kernel programs, its own
// ring buffer) counts what that capture lost here, so that a session under
// the proven switch charges it to its tests as it charges keploy's own. r's
// counts must only ever grow for the agent's life, as every count there does
// (models.CaptureLosses). r may also be a CaptureLossDrainer (drained before
// each read) and a CaptureLossErrReporter (its counts unknown while it errs),
// as the hooks may. Call it before the agent serves. unregister takes r out
// again (a test's cleanup).
func RegisterCaptureLossReporter(r CaptureLossReporter) (unregister func()) {
	if r == nil {
		return func() {}
	}
	extraLossMu.Lock()
	defer extraLossMu.Unlock()
	extraLossNext++
	token := extraLossNext
	extraLossReporters = append(extraLossReporters, registeredLossReporter{r: r, token: token})
	return func() {
		extraLossMu.Lock()
		defer extraLossMu.Unlock()
		for i, x := range extraLossReporters {
			if x.token == token {
				extraLossReporters = append(extraLossReporters[:i:i], extraLossReporters[i+1:]...)
				return
			}
		}
	}
}

// CaptureLossReporters are the reporters RegisterCaptureLossReporter added,
// in the order it added them.
func CaptureLossReporters() []CaptureLossReporter {
	extraLossMu.Lock()
	defer extraLossMu.Unlock()
	out := make([]CaptureLossReporter, 0, len(extraLossReporters))
	for _, x := range extraLossReporters {
		out = append(out, x.r)
	}
	return out
}
