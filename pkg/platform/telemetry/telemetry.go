// Package telemetry collects anonymous usage metrics.
package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

const defaultTeleURL = "https://telemetry.keploy.io/analytics"

// teleURL resolves the telemetry sink at startup. KEPLOY_TELEMETRY_URL lets
// local-dev point at a self-hosted receiver (e.g. http://localhost:3030/analytics).
var teleURL = func() string {
	if v := os.Getenv("KEPLOY_TELEMETRY_URL"); v != "" {
		return v
	}
	return defaultTeleURL
}()

type Telemetry struct {
	Enabled        bool
	OffMode        bool
	logger         *zap.Logger
	InstallationID string
	KeployVersion  string
	Edition        string
	Producer       string
	GlobalMap      *sync.Map
	client         *http.Client
	mu             sync.Mutex // guards closed + inflight.Add + pingWg.Add to prevent Add/Wait race
	inflight       sync.WaitGroup
	inflightN      atomic.Int64
	pingWg         sync.WaitGroup
	closed         atomic.Bool

	// Batched counters for high-frequency recording events.
	// Instead of spawning a goroutine per event, these are incremented atomically
	// and flushed periodically by a single background goroutine.
	recordedTests atomic.Int64
	recordedMocks atomic.Int64
	flushOnce     sync.Once
	flushDone     chan struct{} // closed when flush loop exits; initialized in NewTelemetry
	closeCh       chan struct{} // signals the flush loop to stop
}

type Options struct {
	Enabled        bool
	Version        string
	Edition        string
	Producer       string
	GlobalMap      *sync.Map
	InstallationID string
}

const (
	ProducerCLI         = "cli"
	ProducerKeployAgent = "keploy_agent"
	ProducerK8sAgent    = "k8s_agent"
)

func normalizeProducer(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ProducerCLI:
		return ProducerCLI
	case ProducerKeployAgent:
		return ProducerKeployAgent
	case ProducerK8sAgent:
		return ProducerK8sAgent
	default:
		return ""
	}
}

// ResolveProducer derives the closed-set OSS telemetry producer tag for cmd
// from process signals already present (no user-settable env override):
//   - When cmd == "agent": "k8s_agent" iff KEPLOY_DAEMONSET_ENABLED == "true"
//     (exact) or (isDocker && KUBERNETES_SERVICE_HOST != ""), matching
//     pkg/agent/routes/auth.go (inClusterAgent) so a native agent started as
//     root inside a generic Kubernetes CI pod is not misclassified as a
//     k8s-proxy agent; otherwise "keploy_agent".
//   - For all other commands: "cli" (including VS Code-launched CLIs, which
//     report their launcher via KEPLOY_INVOKER rather than meta.producer).
func ResolveProducer(cmd string, isDocker bool) string {
	if strings.EqualFold(strings.TrimSpace(cmd), "agent") {
		if os.Getenv("KEPLOY_DAEMONSET_ENABLED") == "true" ||
			(isDocker && os.Getenv("KUBERNETES_SERVICE_HOST") != "") {
			return ProducerK8sAgent
		}
		return ProducerKeployAgent
	}
	return ProducerCLI
}

func NewTelemetry(logger *zap.Logger, opt Options) *Telemetry {
	gm := opt.GlobalMap
	if gm == nil {
		gm = &sync.Map{}
	}
	edition := strings.ToLower(strings.TrimSpace(opt.Edition))
	if edition == "" {
		edition = utils.CurrentEdition()
	}
	return &Telemetry{
		Enabled:        opt.Enabled,
		logger:         logger,
		KeployVersion:  opt.Version,
		Edition:        edition,
		Producer:       normalizeProducer(opt.Producer),
		GlobalMap:      gm,
		InstallationID: opt.InstallationID,
		client:         &http.Client{Timeout: 2 * time.Second}, // matches Shutdown drain timeout
		flushDone:      make(chan struct{}),
		closeCh:        make(chan struct{}),
	}
}

// pingInterval bounds how often a long-running process (for example keploy
// agent) emits Ping heartbeats. Rate-limited to once per hour and deduplicated
// process-wide so multiple GetService calls never spawn duplicate Ping loops.
var (
	pingInterval = time.Hour
	nowFunc      = time.Now
	pingGateMu   sync.Mutex
	lastPingAt   time.Time
)

func currentPingInterval() time.Duration {
	pingGateMu.Lock()
	defer pingGateMu.Unlock()
	return pingInterval
}

func currentNow() time.Time {
	pingGateMu.Lock()
	fn := nowFunc
	pingGateMu.Unlock()
	return fn()
}

func allowPing(now time.Time) bool {
	pingGateMu.Lock()
	defer pingGateMu.Unlock()
	if !lastPingAt.IsZero() && now.Sub(lastPingAt) < pingInterval {
		return false
	}
	lastPingAt = now
	return true
}

// sendPingIfAllowed atomically verifies the Telemetry instance is still open,
// consumes the process-wide ping rate-limit window, and reserves an inflight
// slot so Shutdown() always drains the Ping instead of dropping it while
// locking out concurrent Telemetry instances for the rest of pingInterval.
func (tel *Telemetry) sendPingIfAllowed() bool {
	targetURL := teleURL
	if !tel.Enabled || !sendsTo(targetURL) {
		return false
	}
	tel.mu.Lock()
	if tel.closed.Load() {
		tel.mu.Unlock()
		return false
	}
	if !allowPing(currentNow().UTC()) {
		tel.mu.Unlock()
		return false
	}
	tel.inflight.Add(1)
	tel.inflightN.Add(1)
	tel.mu.Unlock()

	tel.dispatchEvent(targetURL, "Ping", true)
	return true
}

func (tel *Telemetry) Ping(ctx context.Context) {
	if !tel.Enabled || ctx.Err() != nil {
		return
	}
	// Send the initial Ping synchronously (non-blocking HTTP dispatch, tracked
	// on tel.inflight) before spawning the periodic loop so short-lived CLI
	// invocations and concurrent Shutdown() calls never drop the sole allowed
	// Ping for the window.
	tel.sendPingIfAllowed()

	interval := currentPingInterval()
	tel.mu.Lock()
	if tel.closed.Load() {
		tel.mu.Unlock()
		return
	}
	tel.pingWg.Add(1)
	tel.mu.Unlock()

	go func() {
		defer tel.pingWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tel.closeCh:
				return
			case <-ticker.C:
				tel.sendPingIfAllowed()
			}
		}
	}()
}

func (tel *Telemetry) TestSetRun(success int, failure int, testSet string, runStatus string) {
	dataMap := map[string]interface{}{
		"Passed-Tests": success,
		"Failed-Tests": failure,
		"Test-Set":     testSet,
		"Run-Status":   runStatus,
	}
	tel.sendTracked("TestSetRun", dataMap)
}

func (tel *Telemetry) TestRun(success int, failure int, testSets int, mocksConsumed int, runStatus string, metadata map[string]interface{}) {
	dataMap := map[string]interface{}{
		"Passed-Tests":   success,
		"Failed-Tests":   failure,
		"Test-Sets":      testSets,
		"Mocks-Consumed": mocksConsumed,
		"Run-Status":     runStatus,
	}
	for k, v := range metadata {
		dataMap[k] = v
	}
	tel.sendTracked(models.TeleEventTestRun, dataMap)
}

func (tel *Telemetry) MockTestRun(utilizedMocks int) {
	dataMap := map[string]interface{}{
		"Utilized-Mocks": utilizedMocks,
	}
	tel.sendTracked("MockTestRun", dataMap)
}

// RecordSessionCompleted fires at the end of any record session that
// actually started recording (frame channels were created and data
// flowed). status is "completed" for a clean exit (or user Ctrl+C)
// and "aborted" for an error path that surfaced a stopReason. Record
// always captures one test-set per invocation, so a test-set count is
// intentionally omitted.
func (tel *Telemetry) RecordSessionCompleted(testCount, mockCount int64, durationMs int64, status string, stopReason string) {
	dataMap := map[string]interface{}{
		"test_count":  testCount,
		"mock_count":  mockCount,
		"duration_ms": durationMs,
		"status":      status,
		// Categorized (low-cardinality) reason the session ended — powers the
		// "where do record sessions get stuck" funnel. Raw reason text is not
		// sent; hard crashes go to Sentry. See CategorizeStopReason.
		"stop_reason": CategorizeStopReason(stopReason),
	}
	tel.sendTracked(models.TeleEventRecordSessionCompleted, dataMap)
}

// TestRunAborted fires when a replay (`keploy test`) invocation stops
// gracefully BEFORE the normal TestRun summary is emitted — e.g. setup or
// instrumentation failed before any test set ran. It carries the same
// categorized stop_reason so the replay funnel can show where test runs die
// on the way in. Not emitted on user interrupt or on a completed run.
func (tel *Telemetry) TestRunAborted(stopReason string) {
	dataMap := map[string]interface{}{
		"status":      "aborted",
		"stop_reason": CategorizeStopReason(stopReason),
	}
	tel.sendTracked(models.TeleEventTestRunAborted, dataMap)
}

func (tel *Telemetry) RecordedTestSuite(testSet string, testsTotal int, mockTotal map[string]int, metadata map[string]interface{}) {
	mockMap := make(map[string]interface{}, len(mockTotal))
	for k, v := range mockTotal {
		mockMap[k] = v
	}
	dataMap := map[string]interface{}{
		"test-set": testSet,
		"tests":    testsTotal,
		"mocks":    mockMap,
	}
	for k, v := range metadata {
		dataMap[k] = v
	}
	tel.sendTracked("RecordedTestSuite", dataMap)
}

func (tel *Telemetry) RecordedTestAndMocks() {
	if !tel.Enabled {
		return
	}
	tel.recordedTests.Add(1)
	tel.ensureFlushLoop()
}

func (tel *Telemetry) RecordedMocks(mockTotal map[string]int) {
	mockMap := make(map[string]interface{}, len(mockTotal))
	for k, v := range mockTotal {
		mockMap[k] = v
	}
	dataMap := map[string]interface{}{
		"mocks": mockMap,
	}
	tel.SendTelemetry("RecordedMocks", dataMap)
}

func (tel *Telemetry) RecordedTestCaseMock(mockType string) {
	if !tel.Enabled {
		return
	}
	tel.recordedMocks.Add(1)
	tel.ensureFlushLoop()
}

// ensureFlushLoop starts a single background goroutine that periodically
// flushes batched recording counters. This replaces the per-event goroutine
// pattern that previously spawned thousands of goroutines under load.
func (tel *Telemetry) ensureFlushLoop() {
	tel.flushOnce.Do(func() {
		go func() {
			defer close(tel.flushDone)
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					tel.flushRecordingCounters()
				case <-tel.closeCh:
					tel.flushRecordingCounters() // final flush
					return
				}
			}
		}()
	})
}

// flushRecordingCounters sends a single batched telemetry event with
// accumulated test and mock counts, then resets the counters.
// Uses sendTracked so Shutdown() waits for the HTTP request to complete.
func (tel *Telemetry) flushRecordingCounters() {
	tests := tel.recordedTests.Swap(0)
	mocks := tel.recordedMocks.Swap(0)
	if tests == 0 && mocks == 0 {
		return
	}
	dataMap := map[string]interface{}{
		"recorded_tests": tests,
		"recorded_mocks": mocks,
	}
	tel.sendTracked("RecordedBatch", dataMap)
}

func (tel *Telemetry) SendTelemetry(eventType string, output ...map[string]interface{}) {
	tel.sendEvent(eventType, false, output...)
}

func (tel *Telemetry) sendTracked(eventType string, output ...map[string]interface{}) {
	tel.sendEvent(eventType, true, output...)
}

func (tel *Telemetry) sendEvent(eventType string, tracked bool, output ...map[string]interface{}) {
	targetURL := teleURL
	if !tel.Enabled || !sendsTo(targetURL) {
		return
	}

	if tracked {
		tel.mu.Lock()
		if tel.closed.Load() {
			tel.mu.Unlock()
			return
		}
		tel.inflight.Add(1)
		tel.inflightN.Add(1)
		tel.mu.Unlock()
	} else if tel.closed.Load() {
		return
	}

	tel.dispatchEvent(targetURL, eventType, tracked, output...)
}

func (tel *Telemetry) dispatchEvent(targetURL, eventType string, tracked bool, output ...map[string]interface{}) {
	event := models.TeleEvent{
		EventType: eventType,
		CreatedAt: currentNow().UTC().Unix(),
	}
	meta := make(map[string]interface{})
	if len(output) > 0 && output[0] != nil {
		for k, v := range output[0] {
			if !isReservedMetaKey(k) {
				meta[k] = v
			}
		}
	}
	if tel.GlobalMap != nil {
		tel.GlobalMap.Range(func(key, value interface{}) bool {
			if k, ok := key.(string); ok && !isReservedMetaKey(k) {
				meta[k] = value
			}
			return true
		})
	}
	// Attach raw environment and host facts without making any client-side
	// internal/customer verdict. Here, before the goroutine, on a fresh map
	// so caller maps are never mutated.
	attachRawFacts(meta)
	if bpfsafety.UnprotectedTrampolinesActive() {
		meta["bpf_unprotected_trampolines"] = true
	}
	if bpfsafety.StaleTrampolineDetected() {
		meta["bpf_stale_trampoline"] = true
	}

	edition := strings.ToLower(strings.TrimSpace(tel.Edition))
	if edition == "" {
		edition = utils.CurrentEdition()
	}
	event.InstallationID = tel.InstallationID
	event.OS = runtime.GOOS
	event.KeployVersion = tel.KeployVersion
	event.Edition = edition
	meta["edition"] = edition
	producer := normalizeProducer(tel.Producer)
	if producer == "" {
		producer = ProducerCLI
	}
	meta["producer"] = producer
	event.Meta = meta
	event.Arch = runtime.GOARCH

	go func() {
		if tracked {
			defer func() {
				tel.inflightN.Add(-1)
				tel.inflight.Done()
			}()
		}

		func() {
			defer func() { _ = recover() }()
			event.IsCI, event.CIProvider = detectCIOrInvoker()
			event.GitRepo = detectGitRepo()
			if hostSentinelPresentBounded() {
				event.Meta[internalBoxSentinelKey] = true
			}
		}()

		event.SentAt = currentNow().UTC().Format(time.RFC3339)

		bin, err := marshalEvent(event)
		if err != nil {
			return
		}

		req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewBuffer(bin))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		utils.SetClientVersionHeadersFor(req.Header, event.KeployVersion, event.Edition)

		resp, err := tel.client.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
}

func (tel *Telemetry) Shutdown() {
	if !tel.Enabled {
		return
	}

	// Flush remaining recording counters BEFORE setting closed,
	// since sendTracked rejects events when closed is true.
	tel.flushRecordingCounters()

	tel.mu.Lock()
	if !tel.closed.CompareAndSwap(false, true) {
		tel.mu.Unlock()
		return
	}
	tel.mu.Unlock()

	// Signal the flush loop and any Ping ticker goroutines to exit.
	close(tel.closeCh)

	// Wait for Ping ticker goroutines to exit so Shutdown leaves no stray
	// Ping loops racing against process exit or test cleanup.
	tel.pingWg.Wait()

	// Wait for the flush loop goroutine to finish so it doesn't leak.
	// Uses a short timeout to avoid blocking shutdown if the loop never started.
	select {
	case <-tel.flushDone:
	case <-time.After(500 * time.Millisecond):
	}

	if tel.inflightN.Load() == 0 {
		return
	}
	if tel.logger != nil {
		tel.logger.Info("Cleaning up running operations...")
	}
	done := make(chan struct{})
	go func() {
		tel.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}
