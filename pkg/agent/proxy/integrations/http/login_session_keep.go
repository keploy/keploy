package http

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// keepForOwnLogin retains a shallow copy of an open test's recording after an
// unseen-login cross-serve marked it used for prune/verdict tracking, so when
// the recording's own login arrives later in the same open test it can still
// receive its own recording once.
func (tr *oneLoginCITracker) keepForOwnLogin(m *models.Mock) {
	if tr == nil || m == nil || m.Name == "" {
		return
	}
	tr.mu.Lock()
	if tr.keptForOwnLogin == nil {
		tr.keptForOwnLogin = make(map[string]*models.Mock, 4)
	}
	if _, exists := tr.keptForOwnLogin[m.Name]; !exists {
		tr.keptForOwnLogin[m.Name] = m.ShallowCopy()
	}
	tr.mu.Unlock()
}

// matchingKeptForOwnLogin returns shallow copies of retained recordings that
// belong to the current open test and match input's exact recorded login
// header(s) and destination. Never returns a recording to any other login.
func (tr *oneLoginCITracker) matchingKeptForOwnLogin(input *req, live destination, own func(*models.Mock) bool) []*models.Mock {
	if tr == nil || input == nil || own == nil {
		return nil
	}
	tr.mu.RLock()
	if len(tr.keptForOwnLogin) == 0 {
		tr.mu.RUnlock()
		return nil
	}
	var out []*models.Mock
	for _, m := range tr.keptForOwnLogin {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !own(m) {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if !hasExactLoginMatch(input, m) {
			continue
		}
		out = append(out, m.ShallowCopy())
	}
	tr.mu.RUnlock()
	return out
}

// consumeKeptForOwnLogin removes name from keptForOwnLogin and reports whether
// it was present so the caller serves it once without re-calling h.claim (the
// underlying mock was already marked used in mockDb for prune/verdict).
func (tr *oneLoginCITracker) consumeKeptForOwnLogin(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.Lock()
	_, ok := tr.keptForOwnLogin[name]
	if ok {
		delete(tr.keptForOwnLogin, name)
	}
	tr.mu.Unlock()
	return ok
}

func appendUniqueMocksByName(base, extra []*models.Mock) []*models.Mock {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, m := range base {
		if m != nil && m.Name != "" {
			seen[m.Name] = struct{}{}
		}
	}
	out := make([]*models.Mock, len(base), len(base)+len(extra))
	copy(out, base)
	for _, m := range extra {
		if m == nil || m.Name == "" {
			continue
		}
		if _, dup := seen[m.Name]; dup {
			continue
		}
		seen[m.Name] = struct{}{}
		out = append(out, m)
	}
	return out
}

func hasHTTPResponseOrSpilled(m *models.Mock) bool {
	return m != nil && (m.Spec.HTTPResp != nil || m.HasSpilledResponse())
}

func httpRespOf(m *models.Mock) *models.HTTPResp {
	if m == nil {
		return nil
	}
	if m.Spec.HTTPResp != nil {
		return m.Spec.HTTPResp
	}
	if m.HasSpilledResponse() {
		if loaded, err := withResponse(m); err == nil && loaded != nil {
			return loaded.Spec.HTTPResp
		}
	}
	return nil
}

// outsideWritePoolHasPlainReceiptAnswer reports whether all recordings in pool
// can safely repeat once used up in outside-of-test second look: a single
// recording on the route (no evidence of distinct per-call answers), or >=2
// recordings whose responses are identical ignoring receipt headers like
// Date/X-Request-Id.
func outsideWritePoolHasPlainReceiptAnswer(pool []*models.Mock) bool {
	if len(pool) == 0 {
		return false
	}
	if len(pool) == 1 {
		return hasHTTPResponseOrSpilled(pool[0])
	}
	ref := httpRespOf(pool[0])
	if ref == nil {
		return false
	}
	for _, m := range pool[1:] {
		resp := httpRespOf(m)
		if resp == nil || !httpOutsideResponsesEqualIgnoringReceiptHeaders(ref, resp) {
			return false
		}
	}
	return true
}

// ruleAPickForCall selects from pool in outside-of-test second look:
//   - For READs (GET/HEAD and read-only POSTs), repeats the last recording
//     after all recordings have been served (1, 2, 3, 3, 3 polling).
//   - For WRITEs, serves each unserved recording once; once all recordings in
//     pool have been used, serves again ONLY when responses are plain identical
//     receipts, and refuses when responses carry distinct per-call data/IDs.
func (h *HTTP) ruleAPickForCall(
	mockDb integrations.MockMemDb,
	pool []*models.Mock,
	isReadOnlyCall bool,
	servedTracker *servedInReplayTracker,
) *models.Mock {
	return h.ruleAPickForCallChecked(mockDb, pool, isReadOnlyCall, servedTracker, outsideWritePoolHasPlainReceiptAnswer)
}

func (h *HTTP) ruleAPickForCallChecked(
	mockDb integrations.MockMemDb,
	pool []*models.Mock,
	isReadOnlyCall bool,
	servedTracker *servedInReplayTracker,
	canRepeat func([]*models.Mock) bool,
) *models.Mock {
	if len(pool) == 0 {
		return nil
	}
	if isReadOnlyCall {
		return h.ruleAPickWithNonConsumingMark(mockDb, pool)
	}
	tr := h.oneLoginCITrackerFor(mockDb)
	inGap := isOutsideCallInGap(mockDb)
	for _, m := range pool {
		if m == nil {
			continue
		}
		if !isReadOnlyCall && inGap && integrations.IsRecordingUsed(mockDb, m) {
			continue
		}
		if tr != nil && tr.wasRuleAServed(m.Name) {
			continue
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			continue
		}
		if tr != nil {
			tr.markRuleAServed(m.Name)
		}
		return m
	}
	if !isReadOnlyCall && len(pool) == 1 && isOutsideCallInGap(mockDb) && !isHTTPPureReceiptResponse(httpRespOf(pool[0])) {
		return nil
	}
	if canRepeat != nil && canRepeat(pool) {
		last := pool[len(pool)-1]
		if last == nil || models.IsMessageDelivery(last) {
			return nil
		}
		if tr != nil {
			tr.markRuleAServed(last.Name)
		}
		return last
	}
	return nil
}
