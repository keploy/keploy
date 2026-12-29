package http

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// passThroughEgressDecision reports whether an outgoing HTTP request should be
// passed through and, if so, the winning rule (mode "skip" or "recordOne").
// It delegates the whole decision to models.ResolvePassThroughEgress — the
// single off-aware, two-tier (user-beats-builtin) entry point shared with
// replay's per-test assertion exclusion — so this parser never re-derives
// "does matched mean passthrough". A false result means either no rule matched
// or the winning rule is mode:"off" (record normally). host is the destination
// authority (request Host header preferred, URL host next); port from dstCfg;
// method gates the built-ins (they are POST-only).
//
// Under the proven switch every fingerprinted built-in path row needs its
// protocol's fingerprint (models.ResolveProven, design v14 §4, U19). With the
// switch off, rows marked alwaysRequire (such as elastic-apm-v2-events) still
// require their fingerprint via models.ResolvePassThroughWithHeader.
func passThroughEgressDecision(opts models.OutgoingOptions, host string, port uint32, method string, u *url.URL, header http.Header) (models.PassThroughRule, bool) {
	if u == nil {
		return models.PassThroughRule{}, false
	}
	return models.ResolvePassThroughEgress(opts.PassThroughPorts, opts.PassThroughHosts, host, port, method, u.Path, header)
}

// serveOnePassThroughMock returns the raw response bytes of ONE recorded HTTP
// mock whose method+path match the request, serving it body-agnostically (no
// query/body/header comparison, no fuzzy match) and WITHOUT consuming it — so
// the same recorded response is served for every matching telemetry call. It
// returns nil when no suitable recorded mock exists (the caller then falls back
// to a synthetic 200). Candidates are drawn from both the per-test and session
// pools; a recordOne mock is tagged type:config (LifetimeSession) at record
// time so it lives in the session pool and is never window-filtered.
func (h *HTTP) serveOnePassThroughMock(mockDb integrations.MockMemDb, input *req, host string, port uint32, queryKeys []string) []byte {
	m := h.findPassThroughMock(mockDb, input, host, port, queryKeys)
	if m == nil {
		return nil
	}
	if out, err := h.buildMockResponseBytes(m); err == nil {
		return out
	}
	return nil
}

// findPassThroughMock selects the hydrated representative mock for a
// pass-through endpoint without copying its body into a flat wire buffer.
func (h *HTTP) findPassThroughMock(mockDb integrations.MockMemDb, input *req, host string, port uint32, queryKeys []string) *models.Mock {
	if mockDb == nil || input == nil || input.url == nil {
		return nil
	}
	// Hold in-flight guard and admit matching HTTP cohort before
	// scanning session mocks for recordOne pass-through answers.
	defer integrations.BeginWindowCall(mockDb)()
	var ptWinKeys []string
	if integrations.WindowKindActive(mockDb, models.HTTP) {
		ptWinKeys = httpWindowKeysFor(input.method, input.url.Path)
		_ = integrations.EnsureWindowCohort(mockDb, models.HTTP, ptWinKeys...)
	}
	var fallback *models.Mock
	tryCandidate := func(m *models.Mock) (*models.Mock, bool) {
		// A response the agent's disk store kept apart is loaded below, once
		// the request gates have passed.
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || (m.Spec.HTTPResp == nil && !m.HasSpilledResponse()) {
			return nil, false
		}
		// A call that ended in a fault is no representative answer: its head
		// would be served whole to every call. The next candidate serves, or
		// the default 200.
		if m.Spec.Fault != nil {
			return nil, false
		}
		if m.Spec.HTTPReq.Method != models.Method(input.method) {
			return nil, false
		}
		if mockURLPath(m.Spec.HTTPReq.URL) != input.url.Path {
			return nil, false
		}
		// Host/port gate: the record key includes host+port, so replay must too —
		// otherwise two collectors on the same path cross-serve, or a recordOne
		// request gets a mock from an unrelated upstream sharing method+path.
		// Best-effort: only enforce a field the recorded mock actually carries.
		if !mockHostPortMatches(m.Spec.HTTPReq, host, port) {
			return nil, false
		}
		// Significant-query gate: for query-multiplexed collectors (queryKeys
		// non-empty, e.g. New Relic's ?method=), the recorded mock must agree
		// with the request on every significant param — otherwise a connect
		// request could be served a metric_data mock. Empty queryKeys keeps the
		// default body/query-agnostic behavior.
		if !mockQueryMatches(m.Spec.HTTPReq, input.url, queryKeys) {
			return nil, false
		}
		loaded, err := withResponse(m)
		if err != nil {
			// The caller falls back to a synthetic 200 when no recorded mock
			// serves, so say once per mock name why this one did not.
			if _, warned := h.ptLoadWarned.LoadOrStore(m.Name, struct{}{}); !warned {
				h.Logger.Warn("pass-through: the recorded response of this mock could not be loaded from the agent's on-disk mock store, so it is skipped; if no other recorded response serves the call, the application gets the default empty 200. Re-run the test set, and if this repeats, report it with this log",
					zap.String("mock", m.Name), zap.Error(err))
			}
			return nil, false
		}
		if loaded.Spec.HTTPResp == nil {
			return nil, false
		}
		// Prefer a 2xx response (a warmup error may also have been recorded
		// before the first success under recordOne's first-2xx policy).
		if isSuccessStatus(loaded.Spec.HTTPResp.StatusCode) {
			return loaded, true
		} else if fallback == nil {
			fallback = loaded
		}
		return nil, false
	}
	if per, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range per {
			if found, ok := tryCandidate(m); ok {
				return found
			}
		}
	}
	if len(ptWinKeys) > 0 && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, ptWinKeys...) {
		var foundMock *models.Mock
		_ = mergeHTTPGiantChunks(mockDb, nil, ptWinKeys, 2048, func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if found, ok := tryCandidate(m); ok {
					foundMock = found
					return false
				}
			}
			return true
		})
		if foundMock != nil {
			return foundMock
		}
	} else {
		if st, err := mockDb.GetStartupMocks(); err == nil {
			for _, m := range st {
				if found, ok := tryCandidate(m); ok {
					return found
				}
			}
		}
		if sess, err := mockDb.GetSessionScopedMocks(); err == nil {
			for _, m := range sess {
				if found, ok := tryCandidate(m); ok {
					return found
				}
			}
		}
	}
	return fallback
}

func isSuccessStatus(code int) bool { return code >= 200 && code < 300 }

// ptRecordKey identifies a recordOne endpoint for record-time de-duplication.
// The body and non-significant query params are excluded by design; host/port
// select the upstream. queryKeys (from the matched rule, in order) names the
// query params that ARE significant to identity — folded in so query-multiplexed
// collectors (New Relic ?method=) keep one mock per operation instead of
// collapsing to a single mock. Empty queryKeys reproduces the path-only key.
func ptRecordKey(scope, method, host string, port uint32, reqPath string, queryKeys []string, query url.Values) string {
	// scope isolates the dedup to one app/session when the recorder is shared
	// across tenants (DaemonSet); empty scope reproduces the classic sidecar key.
	key := scope + "\x00" + method + "\x00" + host + "\x00" + reqPath + "\x00" + itoaU32(port)
	for _, name := range queryKeys {
		key += "\x00" + name + "=" + query.Get(name)
	}
	return key
}

// mockHostPortMatches reports whether the recorded mock's URL host/port agree
// with the live request's. It only enforces a component the mock actually has
// (a mock recorded with a relative/host-less URL, or the request lacking a
// resolved port, doesn't over-filter). Host compare is case-insensitive and
// port-stripped on both sides.
func mockHostPortMatches(mockReq *models.HTTPReq, host string, port uint32) bool {
	u, err := parseRecordedURL(mockReq.URL)
	if err != nil {
		return true // unparseable recorded URL → don't over-filter
	}
	if mh := u.Hostname(); mh != "" && host != "" && !strings.EqualFold(mh, hostOnly(host)) {
		return false
	}
	if mp := u.Port(); mp != "" && port != 0 && mp != strconv.FormatUint(uint64(port), 10) {
		return false
	}
	return true
}

// hostOnly strips a trailing :port from an authority (leaving bracketed IPv6 as
// its bare hostname), for comparing against a mock URL's Hostname().
func hostOnly(h string) string {
	if strings.IndexByte(h, ':') >= 0 {
		if host, _, err := net.SplitHostPort(h); err == nil {
			return host
		}
	}
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

// mockQueryMatches reports whether a recorded mock and the live request agree on
// every significant query param. Empty queryKeys ⇒ true (query-agnostic default).
func mockQueryMatches(mockReq *models.HTTPReq, reqURL *url.URL, queryKeys []string) bool {
	if len(queryKeys) == 0 {
		return true
	}
	reqQ := reqURL.Query()
	for _, name := range queryKeys {
		if mockQueryGet(mockReq, name) != reqQ.Get(name) {
			return false
		}
	}
	return true
}

// mockQueryGet reads a recorded request's query param, preferring the structured
// URLParams map and falling back to parsing the stored full URL.
func mockQueryGet(mockReq *models.HTTPReq, name string) string {
	if v, ok := mockReq.URLParams[name]; ok {
		return v
	}
	if u, err := parseRecordedURL(mockReq.URL); err == nil {
		return u.Query().Get(name)
	}
	return ""
}

func itoaU32(v uint32) string {
	// small, allocation-light uint32→string
	if v == 0 {
		return "0"
	}
	var b [10]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// ptRecorder de-duplicates recordOne captures to at most one representative
// exchange per endpoint key, preferring the first 2xx. Worst case (a warmup
// error precedes the first success) it keeps ≤2 mocks; once a 2xx is seen every
// later capture for that key is dropped. Shared across a parser instance's
// connections; per-app isolation for the proxyless path is handled by the
// enterprise gate (T7), not here.
// ptRecorderMaxKeys bounds ptRecorder.seen so a long-lived agent can't grow it
// without limit (one entry per scope×endpoint). Generous: real telemetry
// endpoint sets are tiny; this only backstops pathological churn.
const ptRecorderMaxKeys = 8192

type ptRecorder struct {
	mu        sync.Mutex
	seen      map[string]*ptSeenState
	logger    *zap.Logger
	capLogged bool // logged the cap-eviction warning once
}

type ptSeenState struct {
	recordedAny bool
	recorded2xx bool
}

// shouldRecord reports whether a recordOne capture for key with the given
// response status should be persisted (and marks state accordingly: take).
func (p *ptRecorder) shouldRecord(key string, statusCode int) bool {
	return p.take(key, statusCode) != nil
}

// ptMark is what one take that said yes set of its key's state, so giveBack
// can unset it.
type ptMark struct {
	p      *ptRecorder
	st     *ptSeenState
	set2xx bool
	setAny bool
}

// giveBack unsets what its take set, as it was before: a representative the
// recording lost as it was handed over (its session's manager dropped it) is
// not one, and the endpoint's next call is recorded in its place, where the
// mark would skip it as a duplicate of a mock no recording holds. What a take
// after it set stays: a 2xx kept after a lost warmup error stands. A key
// evicted since left its state behind, so unsetting it changes nothing the
// recorder reads. Nil-safe.
func (k *ptMark) giveBack() {
	if k == nil {
		return
	}
	k.p.mu.Lock()
	defer k.p.mu.Unlock()
	if k.set2xx {
		k.st.recorded2xx = false
	}
	if k.setAny {
		k.st.recordedAny = false
	}
}

// take is shouldRecord, returning the mark it set (giveBack), or nil for a
// capture not to persist.
func (p *ptRecorder) take(key string, statusCode int) *ptMark {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = make(map[string]*ptSeenState)
	}
	st := p.seen[key]
	if st == nil {
		// Bound the map: in a long-lived multi-app/session agent (scope in the
		// key) it would otherwise grow one entry per (scope × endpoint) forever.
		// At the cap, EVICT one arbitrary entry and keep tracking — returning
		// true here would fail toward unbounded recording of a hot endpoint, the
		// exact mock-bloat this feature exists to prevent. Log once so the silent
		// degradation is visible.
		if len(p.seen) >= ptRecorderMaxKeys {
			for k := range p.seen {
				delete(p.seen, k)
				break
			}
			if !p.capLogged && p.logger != nil {
				p.capLogged = true
				p.logger.Warn("egress passthrough: recordOne dedup map hit cap; evicting (telemetry endpoint churn?)",
					zap.Int("cap", ptRecorderMaxKeys))
			}
		}
		st = &ptSeenState{}
		p.seen[key] = st
	}
	if !st.takes(statusCode) {
		return nil
	}
	mark := &ptMark{p: p, st: st}
	if isSuccessStatus(statusCode) {
		mark.set2xx = true
		mark.setAny = !st.recordedAny
		st.recorded2xx = true
		st.recordedAny = true
		return mark
	}
	mark.setAny = true
	st.recordedAny = true
	return mark
}

// takes is take's rule for a key whose state is st: a capture of statusCode
// is kept until the key's first 2xx is, and one not a 2xx only while the
// key has kept nothing.
func (st *ptSeenState) takes(statusCode int) bool {
	return !st.recorded2xx && (isSuccessStatus(statusCode) || !st.recordedAny)
}

// dropsDuplicate reports whether take would drop a capture of key with
// statusCode as a duplicate of one its key has kept, as of now, setting
// nothing: a key with no state yet takes any capture. Nil-safe: a nil
// recorder drops nothing, as buildHTTPMock dedups nothing without one.
func (p *ptRecorder) dropsDuplicate(key string, statusCode int) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.seen[key]
	return st != nil && !st.takes(statusCode)
}

// passThroughRecordDecision is the record-side counterpart of
// passThroughEgressDecision: it decides whether an outgoing request being
// recorded targets a telemetry/noisy endpoint and, if so, its mode. host is the
// request Host (falling back to URL host); port is the resolved destination port.
func passThroughRecordDecision(opts models.OutgoingOptions, host string, port uint32, method string, u *url.URL, header http.Header) (models.PassThroughRule, bool) {
	return passThroughEgressDecision(opts, host, port, method, u, header)
}
