package pkg

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// AppStallError is returned when a keploy-launched application stops making
// startup progress without ever accepting connections on (or answering at) the
// waited address. Reason names the target whole for console/report output;
// LogReason masks hostnames per ctx's LogKeySession for structured logs.
type AppStallError struct {
	Reason     string
	LogReason  string
	Waited     string
	Hosts      []string
	Listens    []utils.AppListenEndpoint
	PortsKnown bool
	Err        error
}

func (e *AppStallError) Error() string {
	if e == nil {
		return ""
	}
	return e.Reason
}

func (e *AppStallError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ForLog returns an error whose text uses LogReason (hostname-masked per ctx's
// LogKeySession, falling back to Reason when LogReason is empty) while
// preserving errors.Is and errors.As unwrapping to e.
func (e *AppStallError) ForLog() error {
	if e == nil {
		return nil
	}
	text := e.LogReason
	if text == "" {
		text = e.Reason
	}
	return appStallLogError{err: e, text: text}
}

type appStallLogError struct {
	err  *AppStallError
	text string
}

func (e appStallLogError) Error() string { return e.text }
func (e appStallLogError) Unwrap() error { return e.err }

// ListenSetKey returns a stable fingerprint of snap's listening endpoints so
// a kept-alive app that stalled on an earlier set can short-circuit later sets
// targeting the same address when no new listening socket has appeared since.
func ListenSetKey(snap utils.AppTreeState) (string, bool) {
	if !snap.Supported || !snap.Alive {
		return "", false
	}
	keys := make([]string, 0, len(snap.Listens))
	for _, ep := range snap.Listens {
		keys = append(keys, ep.NetNS+"|"+ep.Addr)
	}
	slices.Sort(keys)
	return strings.Join(keys, ","), true
}

// CurrentListenSetKey takes one snapshot (using the test hook when installed)
// and returns ListenSetKey.
func CurrentListenSetKey(ctx context.Context) (string, bool) {
	return ListenSetKey(readAppTreeSnapshot(ctx))
}

// AppProgressWatchSupported reports whether stall detection via process-tree
// snapshots is active on ctx (currently Linux native commands with a tracked
// app PID, or when a test snapshot hook is installed). Callers use this so
// user-facing waiting lines only promise stall detection where it can actually
// happen.
func AppProgressWatchSupported(ctx context.Context) bool {
	if !AppExitEnds(ctx) {
		return false
	}
	return readAppTreeSnapshot(ctx).Supported
}

// defaultAppProgressStallFor is how long a launched application must make zero
// progress before the watchdog declares a stall, counted in checks (not wall
// seconds) so a CPU-starved keploy never falsely trips — matching
// pkg/service/replay/readiness_proven.go's readyStallFor (10m).
const (
	defaultAppProgressStallFor    = 10 * time.Minute
	defaultAppProgressCheckPeriod = time.Second
)

var (
	appProgressMu        sync.RWMutex
	appProgressStallFor  = defaultAppProgressStallFor
	appProgressLimitHook int // when > 0, overrides the check limit directly in tests
	appTreeSnapshotFn    = utils.AppTreeSnapshot
)

// SetAppProgressForTest overrides the stall check limit (when > 0) and/or the
// process-tree snapshot reader for tests (including cross-package replay
// tests). It returns a restore function safe to pass to t.Cleanup.
func SetAppProgressForTest(stallLimit int, snapFn func(context.Context) utils.AppTreeState) func() {
	appProgressMu.Lock()
	prevLimit := appProgressLimitHook
	prevSnap := appTreeSnapshotFn
	appProgressLimitHook = stallLimit
	if snapFn != nil {
		appTreeSnapshotFn = snapFn
	}
	appProgressMu.Unlock()
	return func() {
		appProgressMu.Lock()
		appProgressLimitHook = prevLimit
		appTreeSnapshotFn = prevSnap
		appProgressMu.Unlock()
	}
}

func readAppTreeSnapshot(ctx context.Context) utils.AppTreeState {
	appProgressMu.RLock()
	fn := appTreeSnapshotFn
	appProgressMu.RUnlock()
	return fn(ctx)
}

func appProgressSchedule(stepEvery time.Duration) (stride int, checkEvery time.Duration, limit int) {
	appProgressMu.RLock()
	hook := appProgressLimitHook
	span := appProgressStallFor
	appProgressMu.RUnlock()
	if stepEvery <= 0 {
		stepEvery = acceptPollInterval
	}
	if hook > 0 {
		return 1, stepEvery, hook
	}
	// Throttle /proc scans to ~1s (600 checks = 10m, matching readiness_proven.go)
	// when the caller polls faster (250ms accept waits / 500ms health waits) so
	// large host netns tables are scanned once per second rather than 4x/s.
	stride = 1
	checkEvery = stepEvery
	if stepEvery < defaultAppProgressCheckPeriod {
		stride = int(defaultAppProgressCheckPeriod / stepEvery)
		if stride < 1 {
			stride = 1
		}
		checkEvery = time.Duration(stride) * stepEvery
	}
	limit = int(span / checkEvery)
	if limit < 1 {
		limit = 1
	}
	return stride, checkEvery, limit
}

type procIdentity struct {
	pid   int
	start uint64
}

// AppProgressWatch tracks whether a keploy-launched application is still making
// startup progress while keploy waits for it to accept connections or answer
// its health URL. It implements the same progress rule as proven readiness
// (pkg/service/replay/readiness_proven.go):
//
//   - Before the application listens anywhere: CPU time used by the launched
//     process tree, or a newly observed process (fork/exec), counts as progress
//     so slow starters (e.g. builds, JVM warmup, 10m+ boots) are never cut off.
//   - Once the application listens on one or more sockets, only a newly opened
//     listening socket counts as progress: an app that is up and listening on
//     the wrong port (or wrong bind address) eventually stalls even if its
//     runtime uses background CPU for timers/heartbeats.
//   - On platforms/modes where process-tree inspection is unavailable
//     (Supported == false) or sees no live process (Alive == false), Step never
//     fabricates a stall or claims "no listening ports".
//   - Each checked Step performs at most one process-tree scan.
type AppProgressWatch struct {
	what            string
	addr            string
	stepEvery       time.Duration
	stride          int
	checkEvery      time.Duration
	limit           int
	lastDetail      string
	lastDetailHosts []string

	seenProcs   map[procIdentity]time.Duration
	seenListens map[string]struct{}

	initialized bool
	steps       int
	lastCPU     time.Duration
	lastProcs   int
	lastListens int
	stalls      int
}

// NewAppProgressWatch creates a progress watchdog for a wait on addr whose
// polls happen at stepEvery intervals.
func NewAppProgressWatch(what, addr string, stepEvery time.Duration) *AppProgressWatch {
	if stepEvery <= 0 {
		stepEvery = acceptPollInterval
	}
	stride, checkEvery, limit := appProgressSchedule(stepEvery)
	return &AppProgressWatch{
		what:        what,
		addr:        addr,
		stepEvery:   stepEvery,
		stride:      stride,
		checkEvery:  checkEvery,
		limit:       limit,
		seenProcs:   make(map[procIdentity]time.Duration),
		seenListens: make(map[string]struct{}),
	}
}

// SetLastProbeDetail records the most recent non-2xx health response or error
// (along with any extra hostnames referenced in detail, such as a redirect
// target) so a health-URL stall reports the actual HTTP answer when the
// application IS already listening on the health URL's address while masking
// every referenced hostname in structured logs.
func (w *AppProgressWatch) SetLastProbeDetail(detail string, hosts ...string) {
	if w == nil {
		return
	}
	w.lastDetail = strings.TrimSpace(detail)
	w.lastDetailHosts = slices.Clone(hosts)
}

// Step advances the watchdog by one caller wake-up. On initialization and
// every stride-th wake-up it performs a single snapshot of the launched
// application's process tree and updates the progress/stall counter. It
// returns a non-nil *AppStallError only when the watchdog reaches its
// no-progress limit on a supported platform with a live process tree for a
// keploy-launched application.
func (w *AppProgressWatch) Step(ctx context.Context) *AppStallError {
	if w == nil || !AppExitEnds(ctx) {
		return nil
	}
	if w.initialized {
		w.steps++
		if w.stride > 1 && w.steps%w.stride != 0 {
			return nil
		}
	}

	snap := readAppTreeSnapshot(ctx)
	if !snap.Supported || !snap.Alive {
		return nil
	}

	// Accumulate monotonic CPU across all observed (pid, startTime) pairs so a
	// short-lived child that exits cannot make total CPU regress or fabricate
	// progress.
	for _, p := range snap.Procs {
		id := procIdentity{pid: p.PID, start: p.StartTime}
		if prev, ok := w.seenProcs[id]; !ok || p.CPU > prev {
			w.seenProcs[id] = p.CPU
		}
	}
	var totalCPU time.Duration
	for _, cpu := range w.seenProcs {
		totalCPU += cpu
	}

	for _, ep := range snap.Listens {
		key := ep.NetNS + "|" + ep.Addr
		w.seenListens[key] = struct{}{}
	}

	curProcs := len(w.seenProcs)
	curListens := len(w.seenListens)

	if !w.initialized {
		w.initialized = true
		w.lastCPU = totalCPU
		w.lastProcs = curProcs
		w.lastListens = curListens
		return nil
	}

	var moved bool
	if curListens > 0 {
		// Listening somewhere already: only a newly opened listening socket
		// counts as progress (matches readiness_proven.go progressOf).
		moved = curListens > w.lastListens
	} else {
		// Not yet listening anywhere: CPU work or new processes count as
		// startup progress so slow-booting apps are never cut off.
		moved = totalCPU > w.lastCPU || curProcs > w.lastProcs
	}

	if moved {
		w.stalls = 0
	} else {
		w.stalls++
	}
	w.lastCPU = totalCPU
	w.lastProcs = curProcs
	w.lastListens = curListens

	if w.stalls < w.limit {
		return nil
	}
	return w.buildStallError(ctx, snap)
}

func (w *AppProgressWatch) buildStallError(ctx context.Context, snap utils.AppTreeState) *AppStallError {
	span := (time.Duration(w.stalls) * w.checkEvery).Round(time.Second)
	if span <= 0 {
		span = time.Duration(w.stalls) * w.checkEvery
	}
	measured := "no new listening socket, new process, or CPU time used"
	if len(snap.Listens) > 0 {
		measured = "no new listening socket"
	}
	detailRaw, detailLog := describeObservedListens(ctx, snap, w.addr, w.lastDetail, w.lastDetailHosts...)
	logAddr := models.HostLogName(ctx, w.addr)

	var stallHosts []string
	if h, _, err := net.SplitHostPort(w.addr); err == nil && h != "" {
		stallHosts = append(stallHosts, h)
	}
	for _, h := range w.lastDetailHosts {
		if h != "" && !slices.Contains(stallHosts, h) {
			stallHosts = append(stallHosts, h)
		}
	}

	var reason, logReason string
	if w.what != "" && w.what != "accept a connection" {
		reason = fmt.Sprintf("application stalled without managing to %s on %s (%s across %d checks / %s); %s", w.what, w.addr, measured, w.stalls, span, detailRaw)
		logReason = fmt.Sprintf("application stalled without managing to %s on %s (%s across %d checks / %s); %s", w.what, logAddr, measured, w.stalls, span, detailLog)
	} else {
		reason = fmt.Sprintf("application stalled without accepting a connection on %s (%s across %d checks / %s); %s", w.addr, measured, w.stalls, span, detailRaw)
		logReason = fmt.Sprintf("application stalled without accepting a connection on %s (%s across %d checks / %s); %s", logAddr, measured, w.stalls, span, detailLog)
	}
	return &AppStallError{
		Reason:     reason,
		LogReason:  logReason,
		Waited:     w.addr,
		Hosts:      stallHosts,
		Listens:    slices.Clone(snap.Listens),
		PortsKnown: snap.Supported,
	}
}

// describeObservedListens formats the listening sockets observed in snap
// relative to the waited addr, returning both a raw version (for report/console)
// and a host-redacted version (for structured logs).
//
//   - If a listening socket already matches addr (e.g. a --health-url whose
//     server is up on that port but answering 503/404), it never claims the app
//     is listening "not on" addr; instead it reports the matching endpoint and
//     lastDetail (actual HTTP answer) when available.
//   - If the waited port is bound on a different IP/address (e.g. [::1]:P while
//     dialing 127.0.0.1:P), it reports the exact bound endpoints honestly
//     instead of dropping the port or claiming no listeners exist.
func describeObservedListens(ctx context.Context, snap utils.AppTreeState, addr, lastDetail string, extraHosts ...string) (raw string, forLog string) {
	if !snap.Supported {
		msg := "listening ports for the launched process tree are not inspected on this OS"
		return msg, msg
	}
	if len(snap.Listens) == 0 {
		msg := "no listening TCP ports were found in the launched process tree"
		return msg, msg
	}

	var matched []string
	for _, ep := range snap.Listens {
		if endpointMatchesAddr(ep, addr) && ep.Addr != "" && !slices.Contains(matched, ep.Addr) {
			matched = append(matched, ep.Addr)
		}
	}
	if len(matched) > 0 {
		joined := strings.Join(matched, ", ")
		if lastDetail != "" {
			raw := fmt.Sprintf("the launched process tree is listening on %s (last probe: %s)", joined, lastDetail)
			hosts := make([]string, 0, 1+len(extraHosts))
			hosts = append(hosts, addr)
			hosts = append(hosts, extraHosts...)
			logDetail := models.HostsInText(ctx, lastDetail, hosts...)
			forLog := fmt.Sprintf("the launched process tree is listening on %s (last probe: %s)", joined, logDetail)
			return raw, forLog
		}
		msg := fmt.Sprintf("the launched process tree is listening on %s, but it never answered successfully", joined)
		return msg, msg
	}

	waitedHost, waitedPortStr, err := net.SplitHostPort(addr)
	waitedPort := -1
	if err == nil {
		if p, perr := strconv.Atoi(waitedPortStr); perr == nil {
			waitedPort = p
		}
	}

	hasWaitedPort := waitedPort > 0 && slices.Contains(snap.Ports, waitedPort)
	if !hasWaitedPort && waitedPort > 0 {
		ports := make([]string, len(snap.Ports))
		for i, p := range snap.Ports {
			ports[i] = strconv.Itoa(p)
		}
		msg := fmt.Sprintf("the launched process tree is listening on port(s) %s, not on %d", strings.Join(ports, ", "), waitedPort)
		return msg, msg
	}

	// The waited port IS listened on in the tree, yet not on an address that
	// accepts dials to addr (e.g. [::1]:P while tests dial 127.0.0.1:P).
	var eps []string
	for _, ep := range snap.Listens {
		if ep.Addr != "" && !slices.Contains(eps, ep.Addr) {
			eps = append(eps, ep.Addr)
		}
	}
	if len(eps) == 0 {
		ports := make([]string, len(snap.Ports))
		for i, p := range snap.Ports {
			ports[i] = strconv.Itoa(p)
		}
		msg := fmt.Sprintf("the launched process tree is listening on port(s) %s", strings.Join(ports, ", "))
		return msg, msg
	}
	joined := strings.Join(eps, ", ")
	if waitedHost != "" && waitedPortStr != "" {
		raw = fmt.Sprintf("the launched process tree is listening on %s, not on %s", joined, addr)
		forLog = fmt.Sprintf("the launched process tree is listening on %s, not on %s", joined, models.HostLogName(ctx, addr))
		return raw, forLog
	}
	msg := fmt.Sprintf("the launched process tree is listening on %s", joined)
	return msg, msg
}

// endpointMatchesAddr reports whether a listening socket ep can accept TCP
// connections dialed to addr (matching port and either a wildcard bind, the
// same parsed IP, or loopback when addr's host is localhost).
func endpointMatchesAddr(ep utils.AppListenEndpoint, addr string) bool {
	waitedHost, waitedPortStr, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	waitedPort, err := strconv.Atoi(waitedPortStr)
	if err != nil || ep.Port != waitedPort {
		return false
	}
	epHost, _, err := net.SplitHostPort(ep.Addr)
	if err != nil {
		return true // port-only fallback
	}
	epIP, err1 := netip.ParseAddr(epHost)
	if err1 != nil {
		return strings.EqualFold(epHost, waitedHost)
	}
	if epIP.IsUnspecified() {
		// 0.0.0.0 accepts IPv4; [::] accepts IPv6 (and IPv4 on dual-stack).
		if waitedIP, err2 := netip.ParseAddr(waitedHost); err2 == nil {
			if epIP.Is4() && waitedIP.Is6() && !waitedIP.Is4In6() {
				return false
			}
		}
		return true
	}
	if waitedIP, err2 := netip.ParseAddr(waitedHost); err2 == nil {
		return epIP.Unmap() == waitedIP.Unmap()
	}
	if strings.EqualFold(waitedHost, "localhost") {
		return epIP.IsLoopback()
	}
	// Other hostname — cannot statically prove mismatch from IP alone.
	return true
}

// otherListenPortsFromSnap formats the suffix for SayStillWaiting's periodic
// status line from a single snapshot. It returns "" when no pid is tracked or
// when a listening socket already matches addr.
func otherListenPortsFromSnap(ctx context.Context, addr string) string {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	snap := readAppTreeSnapshot(ctx)
	if !snap.Supported {
		if utils.AppPID(ctx) > 0 {
			return "Listening ports for the launched process tree are not inspected on this OS"
		}
		return ""
	}
	if len(snap.Listens) == 0 {
		return ""
	}
	for _, ep := range snap.Listens {
		if endpointMatchesAddr(ep, addr) {
			return ""
		}
	}
	waitedPort, _ := strconv.Atoi(portStr)
	if !slices.Contains(snap.Ports, waitedPort) {
		listed := make([]string, len(snap.Ports))
		for i, p := range snap.Ports {
			listed[i] = strconv.Itoa(p)
		}
		return fmt.Sprintf("The application listens on %s, not on %s", strings.Join(listed, ", "), portStr)
	}
	var eps []string
	for _, ep := range snap.Listens {
		if ep.Addr != "" && !slices.Contains(eps, ep.Addr) {
			eps = append(eps, ep.Addr)
		}
	}
	return fmt.Sprintf("The application listens on %s, not on %s", strings.Join(eps, ", "), models.HostLogName(ctx, addr))
}

// logAppStall logs a structured error for an AppStallError with the hostname
// masked for log hygiene.
func logAppStall(logger *zap.Logger, err *AppStallError) {
	if logger == nil || err == nil {
		return
	}
	logger.Error(err.LogReason)
}
