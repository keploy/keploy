package record

import (
	"context"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type testWindow struct {
	id        string
	startedAt int64 // unix nanos (ingress request timestamp = window START)
}

// savedTest names a test case where the store holds it: one per name in a set.
type savedTest struct {
	set, name string
}

// AsyncRecorder stamps async metadata on egress mocks that match a declared
// lane. Lane match is the SOLE discriminator; position only sets the anchor.
type AsyncRecorder struct {
	BaseRecordHooks
	logger  *zap.Logger
	lanes   []models.AsyncLane
	parsers map[string]async.AsyncParser

	mu      sync.Mutex
	tests   []testWindow      // ingress windows of the saved test cases, in no order
	testAt  map[savedTest]int // where in tests each named test case is
	seq     map[string]int    // per-lane counter
	lastKey map[string]string // per-poll-lane last emitted value key (change detection)
}

func NewAsyncRecorder(logger *zap.Logger, lanes []models.AsyncLane, parsers map[string]async.AsyncParser) *AsyncRecorder {
	// Fill in any omitted lane names so the stamped Async.Lane value is the
	// same deterministic key the replay engine re-derives.
	return &AsyncRecorder{logger: logger, lanes: models.WithEffectiveNames(lanes), parsers: parsers, testAt: map[savedTest]int{}, seq: map[string]int{}, lastKey: map[string]string{}}
}

// AfterTestCaseInsert tracks each ingress testcase's window START. Uses the
// After hook because TestCase.Name is assigned by InsertTestCase — reading it
// in the Before hook would capture an empty id (anchorAfter). anchorPos is
// timestamp-derived so it is correct either way; the After hook makes the
// human-readable anchorAfter name correct too.
//
// A test case saved under a name its set already holds (two requests with one
// Keploy-Test-Name) replaces the earlier one there, so it takes over its window
// too: replay runs one test, and counting two would arm later values too late.
func (r *AsyncRecorder) AfterTestCaseInsert(_ context.Context, info *TestCaseContext) error {
	if info == nil || info.TestCase == nil {
		return nil
	}
	// By kind: a gRPC test case's times are not in its HTTPReq.
	start, _ := models.TestCaseWindow(info.TestCase)
	w := testWindow{id: info.TestCase.Name, startedAt: start.UnixNano()}
	r.mu.Lock()
	defer r.mu.Unlock()
	if w.id != "" {
		key := savedTest{set: info.TestSetID, name: w.id}
		if i, ok := r.testAt[key]; ok {
			r.tests[i] = w
			return nil
		}
		r.testAt[key] = len(r.tests)
	}
	r.tests = append(r.tests, w)
	return nil
}

// BeforeMockInsert stamps async metadata on any egress mock that matches a
// declared lane. MUST be the Before hook: mockDB.InsertMock persists the mock,
// so a mutation applied After would never reach the recorded YAML (mirrors the
// enterprise obfuscator, which also mutates in Before*).
func (r *AsyncRecorder) BeforeMockInsert(_ context.Context, info *MockContext) error {
	if info == nil || info.Mock == nil || len(r.lanes) == 0 {
		return nil
	}
	m := info.Mock
	// A call still waiting for its answer when the recording stopped carries
	// no complete response value: none at all, or only the head and any
	// partial body received before the upstream went quiet (Fault.AfterHead).
	// Leave it unstamped so it neither seeds a bogus epoch nor gets collapsed
	// as a duplicate: with a lane configured the lane decides at replay
	// (deferring distinct watches to the open-at-stop hold), and without one
	// the fallback hold matches it.
	if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
		return nil
	}
	for _, lane := range r.lanes {
		p := r.parsers[lane.BaseType()]
		if p == nil {
			// Lane is declared but its parser never resolved. ResolveAsyncParsers
			// already reports that once at startup with a fix hint; this fires per
			// mock, so keep it at Debug to avoid flooding a real recording.
			r.logger.Debug("async lane parser unresolved; mock left unstamped — "+
				"ensure lane.type matches a registered integration implementing AsyncParser",
				zap.String("lane", lane.Name), zap.String("type", lane.Type))
			continue
		}
		if !p.MatchesLane(m, lane) {
			continue
		}

		if lane.IsPoll() {
			// Poll lanes emit a minimal value-epoch timeline instead of a
			// stamp-per-cycle: diff this response's value against the last
			// emitted value for the lane. Unchanged => collapse (drop the
			// mock); the first value => epoch-0 (effective from boot);
			// a changed value => a new epoch anchored where it was received.
			key := p.ResponseValueKey(m, lane)
			r.mu.Lock()
			prev, seen := r.lastKey[lane.Name]
			if seen && key == prev {
				r.mu.Unlock()
				info.Skip = true // collapse unchanged cycle
				return nil
			}
			var anchorID string
			var pos int
			if !seen {
				anchorID, pos = models.AnchorStartup, 0 // initial value: effective from boot
			} else {
				anchorID, pos = r.anchorLocked(m.Spec.ResTimestampMock.UnixNano()) // change: where received
			}
			r.seq[lane.Name]++
			seq := r.seq[lane.Name]
			r.lastKey[lane.Name] = key
			r.mu.Unlock()
			m.Spec.Async = &models.AsyncMeta{Lane: lane.Name, Seq: seq, AnchorAfter: anchorID, AnchorPos: pos, Poll: true}
			return nil
		}

		// non-poll async lane: unchanged (anchor by response completion).
		r.mu.Lock()
		r.seq[lane.Name]++
		seq := r.seq[lane.Name]
		anchorID, anchorPos := r.anchorLocked(m.Spec.ResTimestampMock.UnixNano())
		r.mu.Unlock()
		m.Spec.Async = &models.AsyncMeta{Lane: lane.Name, Seq: seq, AnchorAfter: anchorID, AnchorPos: anchorPos}
		return nil
	}
	return nil
}

// anchorLocked returns the "effective testcase" for an async completion at ts:
// the last testcase STARTED at or before ts (its effect arms only from the
// NEXT test, never retroactively altering that test). Returns
// (id-or-startup, 1-based index / count started). Order-independent. Caller holds mu.
func (r *AsyncRecorder) anchorLocked(ts int64) (string, int) {
	id, pos := models.AnchorStartup, 0
	var best int64
	var found bool
	for _, w := range r.tests {
		if w.startedAt <= ts {
			pos++
			if !found || w.startedAt >= best {
				best = w.startedAt
				id = w.id
				found = true
			}
		}
	}
	return id, pos
}

// ResolveAsyncParsers builds stateless parser instances from the global
// registry, keyed by lane.BaseType(). Parsers must implement async.AsyncParser.
func ResolveAsyncParsers(logger *zap.Logger, lanes []models.AsyncLane) map[string]async.AsyncParser {
	out := map[string]async.AsyncParser{}
	for _, lane := range lanes {
		base := lane.BaseType()
		if _, done := out[base]; done {
			continue
		}
		reg := integrations.Registered[integrations.IntegrationType(base)]
		if reg == nil {
			logger.Error("async lane type not registered; its mocks will not be stamped async — "+
				"set async.lanes[].type to a registered integration name",
				zap.String("type", base))
			continue
		}
		if ap, ok := reg.Initializer(logger).(async.AsyncParser); ok {
			out[base] = ap
		} else {
			logger.Error("async lane integration does not implement async.AsyncParser; its mocks will not be stamped async — "+
				"pick a lane type whose integration supports async (currently: http), or add AsyncParser to it",
				zap.String("type", base))
		}
	}
	return out
}
