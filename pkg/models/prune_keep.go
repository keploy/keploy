package models

import "strings"

// PruneMockRef identifies an unconsumed recording and its protocol so
// EvaluatePruneKeep can retain all same-protocol unconsumed candidates when a
// refused late or unattributed call has no narrower owner/closest match.
type PruneMockRef struct {
	Name     string
	Protocol string
}

// PruneKeepInput collects every signal needed to decide whether a replay or
// curation pass may safely delete unconsumed recordings, and which additional
// recording names must be kept so no recording is deleted unless the run proves
// it is not needed.
type PruneKeepInput struct {
	// StatsReadErr holds any error returned while reading mock stats (including
	// ColdCacheServed / ColdCacheCounted) from the agent. Any non-nil error,
	// non-empty MockStats.ColdCacheError, or missing MockStats.ColdCacheCounted
	// when ExactServing is true refuses pruning fail-closed (AllowPrune = false).
	StatsReadErr error
	ExactServing bool
	MockStats    MockStats

	// OutsideRefused holds refused dependency calls observed outside any test
	// window (app startup, between tests, or post-response).
	OutsideRefused []UnmatchedCall

	// TestCaseResults holds per-test replay outcomes whose UnmatchedCalls are
	// inspected for refused calls: NotOwned/Earlier misses keep their closest
	// and earlier counterparts; any own counted data-plane refusal
	// (UnmatchedCall.CountsAgainstTest()) keeps ClosestMock plus every
	// recording belonging to that test in TestOwnedMocks.
	TestCaseResults []TestResult

	// TestOwnedMocks maps each test case ID to all recording names owned by or
	// served to that test (e.g. exact owned mocks, concurrent-serving
	// candidates, mappings.yaml test entries, and recorded-window mocks).
	TestOwnedMocks map[string][]string

	// LastTestID names the last test case of the set so a refused outside/late
	// call read at the set's end with no explicit owner still preserves that
	// test's owned recordings.
	LastTestID string

	// WorkerMocks names the set's worker/outside-window recordings (such as
	// mappings.yaml worker: or mocks recorded outside every test window when
	// no mappings.yaml exists), kept whenever an outside/late call has
	// CountsAgainstTest().
	WorkerMocks []string

	// UnconsumedMocks names unconsumed recordings in the set along with their
	// protocol so a counted outside/late refusal (or an in-test refusal with no
	// ClosestMock) preserves same-protocol candidates recorded inside another
	// test's window (e.g. back-to-back or parallel requests without lifetime).
	UnconsumedMocks []PruneMockRef
}

// OutsideRefusedOwner picks the owning test case ID for an outside/late
// refused call. It falls back to lastTestID only when the call was not
// observed before the first test (MadeBefore == ""), so start-up refusals do
// not pull in the last test's recordings.
func OutsideRefusedOwner(c UnmatchedCall, lastTestID string) string {
	if owner := firstNonEmpty(c.TrailsOf, c.MadeIn, c.Marked.Test, c.MadeAfter); owner != "" {
		return owner
	}
	if c.MadeBefore == "" {
		return lastTestID
	}
	return ""
}

func normalizePruneProtocol(p string) string {
	s := strings.ToLower(strings.TrimSpace(p))
	switch s {
	case "", "unknown":
		return ""
	case "http", "http2", "http/2", "http_client", "https", "sqs":
		return "http"
	case "postgres", "postgresv2", "postgresv3", "postgresql", "pg", "pgx":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "mongo", "mongodb":
		return "mongo"
	case "redis":
		return "redis"
	case "grpc":
		return "grpc"
	case "kafka":
		return "kafka"
	case "pulsar":
		return "pulsar"
	case "generic":
		return "generic"
	default:
		return s
	}
}

// PruneKeepDecision is the fail-closed pruning decision returned by
// EvaluatePruneKeep.
type PruneKeepDecision struct {
	// AllowPrune is false when any required read failed or was uncounted; the
	// caller must skip deletion and preserve all recordings.
	AllowPrune bool
	// RefusalReason describes why AllowPrune is false (empty when AllowPrune is
	// true).
	RefusalReason string
	// KeepNames lists every recording name that must be preserved in addition
	// to consumed mocks (cold-cache served recordings, closest/earlier
	// counterparts of outside/late/NotOwned refused calls, and all owned
	// recordings of any test with a counted own refused call).
	KeepNames map[string]struct{}
}

// EvaluatePruneKeep implements the shared fail-closed pruning rule used by
// `keploy test --remove-unused-mocks`, enterprise curation (`curate.go`), and
// k8s-proxy two-pass replay (`twopass.go`): a recording may only be deleted if
// every required stats read succeeded, it was not served from the cold cache,
// it is not the counterpart of a refused outside/late call, and it belongs to
// no test that had a counted own refused dependency call.
func EvaluatePruneKeep(in PruneKeepInput) PruneKeepDecision {
	switch {
	case in.StatsReadErr != nil:
		return PruneKeepDecision{
			AllowPrune:    false,
			RefusalReason: "could not read cold-cache served recording names from the agent",
		}
	case in.MockStats.ColdCacheError != "":
		return PruneKeepDecision{
			AllowPrune:    false,
			RefusalReason: "agent could not read cold-cache served recording names from its proxy",
		}
	case !in.MockStats.ColdCacheCounted && in.ExactServing:
		return PruneKeepDecision{
			AllowPrune:    false,
			RefusalReason: "agent did not report cold-cache served recording names",
		}
	}

	keep := make(map[string]struct{})
	add := func(name string) {
		if name != "" {
			keep[name] = struct{}{}
		}
	}

	for _, name := range in.MockStats.ColdCacheServed {
		add(name)
	}

	keepUnconsumedAll := false
	keepUnconsumedProtos := make(map[string]struct{})
	markUnconsumedProto := func(proto string) {
		np := normalizePruneProtocol(proto)
		if np == "" {
			keepUnconsumedAll = true
			return
		}
		keepUnconsumedProtos[np] = struct{}{}
	}

	hasOutsideCounted := false
	for _, c := range in.OutsideRefused {
		add(c.ClosestMock)
		add(c.Earlier)
		if c.CountsAgainstTest() {
			hasOutsideCounted = true
			markUnconsumedProto(c.Protocol)
			if owner := OutsideRefusedOwner(c, in.LastTestID); owner != "" {
				for _, name := range in.TestOwnedMocks[owner] {
					add(name)
				}
			}
		}
	}
	if hasOutsideCounted {
		for _, name := range in.WorkerMocks {
			add(name)
		}
	}

	for _, tr := range in.TestCaseResults {
		hasOwnRefused := false
		for _, c := range tr.FailureInfo.UnmatchedCalls {
			if c.NotOwned {
				add(c.ClosestMock)
				add(c.Earlier)
				if c.ClosestMock == "" && c.CountsAgainstTest() {
					markUnconsumedProto(c.Protocol)
				}
				continue
			}
			if c.CountsAgainstTest() {
				markUnconsumedProto(c.Protocol)
			}
			if c.Earlier != "" {
				add(c.ClosestMock)
				add(c.Earlier)
			}
			if tr.Status == TestStatusPassed && c.CountsAgainstTest() {
				hasOwnRefused = true
				add(c.ClosestMock)
			}
		}
		if hasOwnRefused && tr.TestCaseID != "" {
			for _, name := range in.TestOwnedMocks[tr.TestCaseID] {
				add(name)
			}
		}
	}

	if keepUnconsumedAll || len(keepUnconsumedProtos) > 0 {
		for _, ref := range in.UnconsumedMocks {
			if ref.Name == "" {
				continue
			}
			if keepUnconsumedAll {
				add(ref.Name)
				continue
			}
			np := normalizePruneProtocol(ref.Protocol)
			if np == "" {
				add(ref.Name)
				continue
			}
			if _, ok := keepUnconsumedProtos[np]; ok {
				add(ref.Name)
			}
		}
	}

	return PruneKeepDecision{
		AllowPrune: true,
		KeepNames:  keep,
	}
}
