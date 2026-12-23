package replay

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A replay answers the app's outgoing calls from its mocks, and a call no mock
// answers is not sent anywhere: the proxy answers it itself (an HTTP 502, a
// closed connection, a synthetic DNS answer). keptInside collects, for the
// whole run, each destination the app called that way, so the run's output
// names each one once, with how many calls it took and how real egress would
// be opened for it, in one line. The misses themselves are still reported per
// test. Each entry of that line names a host as the agent's own lines do, by
// its shape beside its host tag ({}.{}.{}. #3fa2c1d0e9b8): the app chose the
// name (a tenant's, a customer's), and the line reaches log stores. The console and the report
// name each miss's host whole beside the same tag.

// KeptInsidePrefix starts that report's line.
const KeptInsidePrefix = "kept inside the replay: "

// keptInsideOptIn is how a replay is let out to the real network: only by a
// named setting, each of which says so at start (agent.RealEgressPrefix).
const keptInsideOptIn = "test.allowEgress: [dns] (--allow-egress dns) sends an unrecorded DNS name to the host's and public resolvers; " +
	"any other call reaches its real destination only through a bypassRules entry, --global-passthrough or --mocking=false, " +
	"each logged at start as \"real egress opened by ...\". A call the app needs answered belongs in a recording: re-record it"

// keptDest is one destination a replay kept inside.
type keptDest struct {
	protocol    string
	destination string
	// unnamed: the miss's parser reported no destination.
	unnamed bool
	// hostTag is the tag of destination's host (models.HostTag) the agent
	// named it by: the first a miss of it carried.
	hostTag string
	calls   int
}

// keptInside is the run's set of destinations kept inside the replay, in the
// order each was first missed. The zero value is ready to use.
type keptInside struct {
	mu               sync.Mutex
	dests            map[string]*keptDest
	order            []string
	inTestCalls      int
	outsideTestCalls int
}

// add counts misses made during a test (in-test reads). An answered call
// (models.UnmatchedCall.Answer, exact serving) is no miss, and a connection
// that sent nothing (models.MatchPhaseNoRequest) asked for nothing.
func (k *keptInside) add(read []models.UnmatchedCall) {
	k.addClassified(read, false)
}

// addOutsideTest counts misses made outside every test (before first test,
// between tests, held/late, or after last test) so sayKeptInside can report the
// exact in-test vs outside-test split alongside logOutsideTestMisses.
func (k *keptInside) addOutsideTest(read []models.UnmatchedCall) {
	k.addClassified(read, true)
}

func (k *keptInside) addClassified(read []models.UnmatchedCall, outsideTest bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, c := range read {
		if c.Answer != "" || c.MatchPhase == models.MatchPhaseNoRequest {
			continue
		}
		protocol, dest, unnamed := keptDestination(c)
		key := protocol + "\x00" + dest
		d, ok := k.dests[key]
		if !ok {
			if k.dests == nil {
				k.dests = map[string]*keptDest{}
			}
			d = &keptDest{protocol: protocol, destination: dest, unnamed: unnamed}
			k.dests[key] = d
			k.order = append(k.order, key)
		}
		if d.hostTag == "" {
			d.hostTag = c.HostTag
		}
		d.calls++
		if outsideTest {
			k.outsideTestCalls++
		} else {
			k.inTestCalls++
		}
	}
}

// keptDestination names a miss's destination: a DNS miss by the name looked
// up (its summary is "<qtype> <name>"), any other by the destination its
// parser reported, and one whose parser named none (unnamed) by its protocol
// alone.
func keptDestination(c models.UnmatchedCall) (protocol, dest string, unnamed bool) {
	protocol = c.Protocol
	if protocol == "" {
		protocol = "unknown"
	}
	if strings.EqualFold(protocol, "DNS") {
		name := c.ActualSummary
		if _, after, ok := strings.Cut(name, " "); ok {
			name = after
		}
		return "DNS", strings.TrimSuffix(strings.TrimSpace(name), "."), false
	}
	if c.Destination != "" {
		return protocol, c.Destination, false
	}
	return protocol, "(the " + protocol + " parser did not name the destination)", true
}

// logName is how a zap log line names d: always shaped beside its host tag
// (models.TaggedHostLogName) so keploy-logs-*.txt, Sentry, and debug bundles
// never receive clear tenant/customer hostnames. Local CLI runs additionally
// print clear names to stdout through writeLocalConsoleLine (never zap).
func (d keptDest) logName() string {
	switch {
	case d.unnamed:
		return d.destination
	case d.protocol == "DNS":
		return models.TaggedHostLogName(d.destination+".", d.hostTag)
	default:
		return models.TaggedHostLogName(d.destination, d.hostTag)
	}
}

// keptInsideState is a deep snapshot of keptInside so a silent migration learn
// pass can restore pre-pass state without leaking misses into the real replay.
type keptInsideState struct {
	dests            map[string]*keptDest
	order            []string
	inTestCalls      int
	outsideTestCalls int
}

func (k *keptInside) save() keptInsideState {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := keptInsideState{
		order:            append([]string(nil), k.order...),
		inTestCalls:      k.inTestCalls,
		outsideTestCalls: k.outsideTestCalls,
	}
	if len(k.dests) > 0 {
		s.dests = make(map[string]*keptDest, len(k.dests))
		for key, d := range k.dests {
			cp := *d
			s.dests[key] = &cp
		}
	}
	return s
}

func (k *keptInside) restore(s keptInsideState) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dests = s.dests
	k.order = s.order
	k.inTestCalls = s.inTestCalls
	k.outsideTestCalls = s.outsideTestCalls
}

// snapshot returns the destinations in the order each was first missed, plus
// the exact breakdown between in-test and outside-test misses.
func (k *keptInside) snapshot() (dests []keptDest, inTest, outsideTest int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]keptDest, 0, len(k.order))
	for _, key := range k.order {
		out = append(out, *k.dests[key])
	}
	return out, k.inTestCalls, k.outsideTestCalls
}

// sayKeptInside logs, once for the run, in one line, each destination the
// replay kept inside, with how many calls it took, and how real egress is
// opened. The line names every one (kept): a destination left out of it is a
// call the user is never told did not reach its destination.
func (r *Replayer) sayKeptInside() {
	dests, inTestCalls, outsideTestCalls := r.keptInside.snapshot()
	if len(dests) == 0 {
		return
	}
	// DNS names first, then the named destinations, then the calls whose
	// parser named none, each group by name: the same run prints them in the
	// same order whatever order its tests ran in.
	group := func(d keptDest) int {
		switch {
		case d.protocol == "DNS":
			return 0
		case d.unnamed:
			return 2
		default:
			return 1
		}
	}
	sort.SliceStable(dests, func(i, j int) bool {
		if gi, gj := group(dests[i]), group(dests[j]); gi != gj {
			return gi < gj
		}
		if dests[i].destination != dests[j].destination {
			return dests[i].destination < dests[j].destination
		}
		return dests[i].protocol < dests[j].protocol
	})
	totalCalls := 0
	kept := make([]string, 0, len(dests))
	clearKept := make([]string, 0, len(dests))
	for _, d := range dests {
		totalCalls += d.calls
		kept = append(kept, fmt.Sprintf("%s %s (%d)", d.protocol, d.logName(), d.calls))
		clearKept = append(clearKept, fmt.Sprintf("%s %s (%d)", d.protocol, d.destination, d.calls))
	}
	msg := KeptInsidePrefix + "no recorded mock answered the app's calls to these destinations, so keploy answered each call itself and relayed none of them to its destination"
	fields := []zap.Field{
		zap.Int("destinations", len(dests)),
		zap.Int("calls", totalCalls),
	}
	if inTestCalls > 0 && outsideTestCalls > 0 {
		msg = fmt.Sprintf("%s (%d total: %d during tests, %d outside tests)", msg, totalCalls, inTestCalls, outsideTestCalls)
		fields = append(fields,
			zap.Int("during_tests", inTestCalls),
			zap.Int("outside_tests", outsideTestCalls),
		)
	}
	fields = append(fields,
		zap.Strings("kept", kept),
		zap.String("opt_in", keptInsideOptIn),
	)
	r.logger.Info(msg, fields...)
	writeLocalConsoleLine(r.config, "%s%s\n", KeptInsidePrefix, strings.Join(clearKept, ", "))
}
