package agent

import (
	"context"
	"time"

	"go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	// DefaultHandoffMaxCount caps how many test cases the agent retains in
	// memory during a control-plane recording handoff while no /agent/incoming
	// stream is attached. Past this bound, the drainer continues consuming
	// tcChan (so ingress never stalls), drops excess test cases, and counts
	// each drop via syncMock.NoteNotHandedOn.
	DefaultHandoffMaxCount = 256

	// DefaultHandoffMaxBytes caps the estimated resident bytes retained in the
	// handoff buffer across the gap between outgoing and replacement owners.
	DefaultHandoffMaxBytes int64 = 16 * 1024 * 1024

	// DefaultHandoffTTL bounds how long buffered handoff test cases stay
	// resident waiting for a replacement /agent/incoming stream. Once the TTL
	// expires (e.g., uninstall or scale-to-0 mid-recording), buffered items are
	// freed and counted via NoteNotHandedOn while the drainer keeps draining
	// tcChan so ingress never blocks.
	DefaultHandoffTTL = 60 * time.Second

	// handoffBaseTestCaseBytes is the minimum per-test-case overhead charged
	// against DefaultHandoffMaxBytes even when request/response bodies are empty.
	handoffBaseTestCaseBytes int64 = 512
)

// SetHandoffBufferLimits overrides the count, byte, and TTL bounds of the
// recording-handoff buffer on this Agent. Non-positive values keep the
// corresponding DefaultHandoff* defaults. Intended for deterministic tests and
// targeted tuning; set before SetGracefulShutdown.
func (a *Agent) SetHandoffBufferLimits(maxCount int, maxBytes int64, ttl time.Duration) {
	a.handoffMu.Lock()
	a.handoffMaxCount = maxCount
	a.handoffMaxBytes = maxBytes
	a.handoffTTL = ttl
	a.handoffMu.Unlock()
}

func (a *Agent) effectiveHandoffLimits() (maxCount int, maxBytes int64, ttl time.Duration) {
	a.handoffMu.Lock()
	maxCount = a.handoffMaxCount
	maxBytes = a.handoffMaxBytes
	ttl = a.handoffTTL
	a.handoffMu.Unlock()
	if maxCount <= 0 {
		maxCount = DefaultHandoffMaxCount
	}
	if maxBytes <= 0 {
		maxBytes = DefaultHandoffMaxBytes
	}
	if ttl <= 0 {
		ttl = DefaultHandoffTTL
	}
	return maxCount, maxBytes, ttl
}

// HandoffBufferedCount returns the number of test cases currently retained in
// the recording-handoff buffer.
func (a *Agent) HandoffBufferedCount() int {
	a.handoffMu.Lock()
	n := len(a.handoffBuf)
	a.handoffMu.Unlock()
	return n
}

// TakeHandoffTestCases hands off any test cases buffered during a prior
// recording-owner handoff (in FIFO order) along with the count of test cases
// dropped due to handoff buffer bounds or TTL expiry since the last takeover.
// Called by /agent/incoming right after StartIncomingProxy stops the drainer.
func (a *Agent) TakeHandoffTestCases() ([]*models.TestCase, uint64) {
	a.handoffMu.Lock()
	buf := a.handoffBuf
	a.handoffBuf = nil
	a.handoffBytes = 0
	dropped := a.handoffDropped
	a.handoffDropped = 0
	a.handoffMu.Unlock()
	return buf, dropped
}

// ReturnHandoffTestCases puts back any undelivered handoff test cases (e.g., if
// a replacement /agent/incoming stream closes before finishing its backlog) at
// the front of the handoff buffer, respecting the configured count and byte
// bounds and counting any overflow via NoteNotHandedOn.
func (a *Agent) ReturnHandoffTestCases(remaining []*models.TestCase) {
	if len(remaining) == 0 {
		return
	}
	maxCount, maxBytes, _ := a.effectiveHandoffLimits()
	var mgr *syncMock.SyncMockManager
	if a.setupCtx != nil {
		mgr = syncMock.FromContextOrGlobal(a.setupCtx)
	} else {
		mgr = syncMock.Get()
	}

	a.handoffMu.Lock()
	combined := make([]*models.TestCase, 0, len(remaining)+len(a.handoffBuf))
	combined = append(combined, remaining...)
	combined = append(combined, a.handoffBuf...)

	kept := make([]*models.TestCase, 0, min(len(combined), maxCount))
	var keptBytes int64
	var dropped []*models.TestCase
	for _, tc := range combined {
		if tc == nil {
			continue
		}
		sz := estimateTestCaseBytes(tc)
		if len(kept) < maxCount && keptBytes+sz <= maxBytes {
			kept = append(kept, tc)
			keptBytes += sz
			continue
		}
		dropped = append(dropped, tc)
	}
	a.handoffBuf = kept
	a.handoffBytes = keptBytes
	a.handoffDropped += uint64(len(dropped))
	a.handoffMu.Unlock()

	for _, tc := range dropped {
		discardHandoffUpload(a.logger, tc)
		noteHandoffDrop(mgr, tc)
	}
}

// clearHandoffBuffer discards any buffered handoff test cases and resets the
// handoff drop counter on a terminal (non-handoff) graceful shutdown.
func (a *Agent) clearHandoffBuffer() {
	a.handoffMu.Lock()
	stale := a.handoffBuf
	a.handoffBuf = nil
	a.handoffBytes = 0
	a.handoffDropped = 0
	a.handoffMu.Unlock()
	for _, tc := range stale {
		discardHandoffUpload(a.logger, tc)
	}
}

// stopDrainerLocked cancels any active tcChan drainer and waits for its
// goroutine to exit before returning, so neither StartIncomingProxy nor a new
// SetGracefulShutdown can race with a prior drainer on tcChan or handoffBuf.
// Caller must hold a.drainMu.
func (a *Agent) stopDrainerLocked() {
	cancel := a.drainCancel
	done := a.drainDone
	a.drainCancel = nil
	a.drainDone = nil
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (a *Agent) runHandoffDrainer(drainCtx context.Context, done chan struct{}, streamCtx context.Context, tc <-chan *models.TestCase) {
	defer close(done)
	if streamCtx != nil {
		select {
		case <-streamCtx.Done():
		case <-drainCtx.Done():
			return
		}
	}

	maxCount, maxBytes, ttl := a.effectiveHandoffLimits()
	mgr := syncMock.FromContextOrGlobal(a.setupCtx)
	timer := time.NewTimer(ttl)
	defer timer.Stop()
	ttlCh := timer.C
	expired := false

	for {
		select {
		case <-drainCtx.Done():
			return
		case <-ttlCh:
			ttlCh = nil
			expired = true
			a.expireHandoffBuffer(mgr, ttl)
		case item, ok := <-tc:
			if !ok {
				return
			}
			if item == nil {
				continue
			}
			if expired {
				a.dropHandoffItem(mgr, item)
				continue
			}
			a.appendHandoffItem(mgr, item, maxCount, maxBytes)
		}
	}
}

func (a *Agent) appendHandoffItem(mgr *syncMock.SyncMockManager, item *models.TestCase, maxCount int, maxBytes int64) {
	sz := estimateTestCaseBytes(item)
	a.handoffMu.Lock()
	if len(a.handoffBuf) < maxCount && a.handoffBytes+sz <= maxBytes {
		a.handoffBuf = append(a.handoffBuf, item)
		a.handoffBytes += sz
		a.handoffMu.Unlock()
		return
	}
	a.handoffDropped++
	a.handoffMu.Unlock()

	discardHandoffUpload(a.logger, item)
	noteHandoffDrop(mgr, item)
}

func (a *Agent) dropHandoffItem(mgr *syncMock.SyncMockManager, item *models.TestCase) {
	a.handoffMu.Lock()
	a.handoffDropped++
	a.handoffMu.Unlock()

	discardHandoffUpload(a.logger, item)
	noteHandoffDrop(mgr, item)
}

func (a *Agent) expireHandoffBuffer(mgr *syncMock.SyncMockManager, ttl time.Duration) {
	a.handoffMu.Lock()
	expired := a.handoffBuf
	expiredBytes := a.handoffBytes
	a.handoffBuf = nil
	a.handoffBytes = 0
	a.handoffDropped += uint64(len(expired))
	a.handoffMu.Unlock()

	for _, item := range expired {
		discardHandoffUpload(a.logger, item)
		noteHandoffDrop(mgr, item)
	}
	if len(expired) > 0 && a.logger != nil {
		a.logger.Warn("agent: handoff buffer TTL expired before a replacement incoming stream attached; discarded buffered test cases",
			zap.Int("discarded", len(expired)),
			zap.Int64("bytes", expiredBytes),
			zap.Duration("ttl", ttl))
	}
}

// noteHandoffDrop counts tc, dropped by the hand-off buffer, and queues its
// span for the stream that takes the recording over: the calls it made were
// handed on already.
func noteHandoffDrop(mgr *syncMock.SyncMockManager, tc *models.TestCase) {
	mgr.NoteNotHandedOn()
	start, end := models.TestCaseWindow(tc)
	mgr.TellLeftOut(start, end, models.LeftOutNotHandedOn)
}

func discardHandoffUpload(logger *zap.Logger, tc *models.TestCase) {
	if tc != nil && tc.HasBinaryFile {
		conn.RemoveFormFiles(logger, tc.HTTPReq.Form)
	}
}

func estimateTestCaseBytes(tc *models.TestCase) int64 {
	if tc == nil {
		return 0
	}
	sz := handoffBaseTestCaseBytes +
		int64(len(tc.Name)+len(tc.Description)+len(tc.Curl)+len(tc.HTTPReq.URL)+len(tc.HTTPReq.Body)+len(tc.HTTPResp.Body)+len(tc.GrpcReq.Body.DecodedData)+len(tc.GrpcResp.Body.DecodedData))
	for k, v := range tc.HTTPReq.Header {
		sz += int64(len(k) + len(v))
	}
	for k, v := range tc.HTTPResp.Header {
		sz += int64(len(k) + len(v))
	}
	for k, v := range tc.GrpcReq.Headers.PseudoHeaders {
		sz += int64(len(k) + len(v))
	}
	for k, v := range tc.GrpcReq.Headers.OrdinaryHeaders {
		sz += int64(len(k) + len(v))
	}
	for k, v := range tc.GrpcResp.Headers.PseudoHeaders {
		sz += int64(len(k) + len(v))
	}
	for k, v := range tc.GrpcResp.Headers.OrdinaryHeaders {
		sz += int64(len(k) + len(v))
	}
	for _, m := range tc.GrpcReq.AdditionalMessages {
		sz += int64(len(m.DecodedData))
	}
	for _, m := range tc.GrpcResp.AdditionalMessages {
		sz += int64(len(m.DecodedData))
	}
	return sz
}
