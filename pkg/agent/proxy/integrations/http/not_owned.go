package http

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// notOwnedRecording is, for a request no mock answered under exact serving
// (the proven switch), the staged recording that is this very call (the
// strict comparison, strictDiff) which the open view does not show: another
// test's, any test's with no test open, or a worker-scope one whose place the
// run has not reached (integrations.StagedFinder). The call was made where it
// was not recorded: record's judging reads it to bake the recording into the
// worker scope (design v14, a2). nil when there is none, or the store
// keeps no staged mocks to look in. ctx carries the request's destination as
// it came (liveDestination).
//
// The store is asked of call, the round the request's first read found it
// made in (integrations.CallRound, marked before any matcher read the
// store): it names no recording that read's view held as its own, and none
// once the replay staged another set, which restaged then says
// (restagedNote), for the miss to tell. The zero CallRound names nothing.
func notOwnedRecording(ctx context.Context, input *req, mockDb integrations.MockMemDb, n strictNoise, call integrations.CallRound) (found *models.Mock, restaged bool) {
	return notOwnedRecordingBefore(ctx, input, mockDb, n, call, time.Time{})
}

// notOwnedRecordingBefore is notOwnedRecording, naming, when before is not
// zero, only a recording made before it at record (its request time): for a
// call one more than the open test recorded (extraCall), before is the
// earliest of the test's own recordings of it. The test windows of a
// recording run one after another, so a per-test recording made before the
// test's own is an earlier test's, which the replay passed without making it
// there (that test was skipped, or the call moved on): the call is that
// recording, made here. A later test's identical recording, which the
// replay has not reached, is never named for it, nor one with no request
// time, which keploy cannot place.
func notOwnedRecordingBefore(ctx context.Context, input *req, mockDb integrations.MockMemDb, n strictNoise, call integrations.CallRound, before time.Time) (found *models.Mock, restaged bool) {
	if call.Read() {
		if ep, okEp := integrations.StagingEpochOf(mockDb); okEp && ep == call.Epoch() &&
			httpPlainBodyProvablyAbsentInSet(ctx, mockDb, input, n) {
			if epAfter, okAfter := integrations.StagingEpochOf(mockDb); okAfter && epAfter == call.Epoch() {
				return nil, false
			}
		}
	}
	live := liveDestination(ctx, input)
	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	checkPlainBody := len(input.body) > 0 && n.body.Empty() && !hasEnv
	// accepted is what match last accepted: the store names it unless
	// another miss spent its name first, and then offers the next.
	var accepted *models.Mock
	match := func(m *models.Mock) bool {
		if m.Spec.HTTPReq == nil || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if !hasEnv && !sieve.mayBe(m) {
			return false
		}
		if checkPlainBody && !httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 && len(m.Spec.Clocks) == 0 &&
			plainBodyCannotMatchExact(recordedBody(m.Spec.HTTPReq), input.body) {
			return false
		}
		if !strictFitsMock(ctx, input, live, m, n) {
			return false
		}
		if at := m.Spec.ReqTimestampMock; !before.IsZero() && (at.IsZero() || !at.Before(before)) {
			return false
		}
		accepted = m
		return true
	}
	name := ""
	switch f := mockDb.(type) {
	case integrations.StagedKeyFinder:
		path := ""
		if input.url != nil {
			path = input.url.Path
		}
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		name, restaged = f.FindStagedNotOwnedByKeys(models.HTTP, call, RequestKeysOf(input.method, path, target, n.loose()), match)
	case integrations.StagedFinder:
		name, restaged = f.FindStagedNotOwned(models.HTTP, call, match)
	}
	if restaged || name == "" || accepted == nil || accepted.Name != name {
		return nil, restaged
	}
	return accepted, false
}

// restagedNote is what a miss says when the replay staged a test set again
// while the call was decided: its matcher, held to the call's first read
// (integrations.HoldToRound), found nothing to answer it with, or its lookup
// of a recording made elsewhere (notOwnedRecording) named none. The next
// set, or the same set for a replaced agent, which the store does not tell
// apart.
const restagedNote = "keploy replay staged a test set again while it decided this request, so keploy answered it with no recording and names none made elsewhere for it: a request is never answered with, nor named as, a recording of a staging made after it began."

// amzTargetHeader names an AWS JSON-protocol call's action.
const amzTargetHeader = "X-Amz-Target"

// The request keys (models.RequestKeys) the agent's disk store indexes HTTP
// recordings by, so that a miss's diagnosis decodes only the recordings that
// may be its call. The strict comparison (strictDiff) decides; a key only
// narrows, so every call strictDiff takes for a recording asks by a key the
// recording is under:
//
//   - exact: the method, the path's segments and the X-Amz-Target; a
//     recording whose comparison tolerates no other path or target.
//   - learned: the method and number of path segments; a recording that
//     learned a path segment or its target as noise (or whose target the
//     obfuscator redacted), which a call of another path or target is.
//   - shape: the method and number of path segments; every recording. A call
//     asks by it alone when keploy.yml's noise reaches the path (url noise)
//     or the target (header noise): the recording's path and target as
//     recorded then say nothing of the call's.
//
// A path's segments are split as pathDiffs splits them (pathSegments). The
// method is compared as is, and two paths of different segment counts
// differ, learned noise or not. keploy.yml's url noise is masked within a
// path before its segments are counted: a pattern that matches across a "/"
// can make two paths of different counts the same, a call the shape key does
// not find; the miss then names no recording, and judging bakes nothing.
func requestKeyExact(method string, segs []string, target string) string {
	return "=" + method + "\x00" + strings.Join(segs, "/") + "\x00" + target
}

func requestKeyLearned(method string, segs int) string {
	return "~" + method + "\x00" + strconv.Itoa(segs)
}

func requestKeyShape(method string, segs int) string {
	return "#" + method + "\x00" + strconv.Itoa(segs)
}

// requestKeyNorm is the single coarse request key of an HTTP call whose path
// contains one or more dynamic or date/timestamp segments: "@" followed by
// idKey(method, path). Returns "" when the path has no folded segment (the
// exact request key already identifies it).
func requestKeyNorm(method, path string) string {
	ik := idKey(method, foldHTTPWindowISOTimestamps(path))
	if strings.IndexByte(ik, 0) < 0 {
		return ""
	}
	return "@" + ik
}

// CoarseRequestKeyOf returns the coarse request key (method + normalized path
// with moving ID/date/timestamp segments folded) indexed by models.RequestKeys
// when path carries at least one moving segment, or "" otherwise. Callers of
// key-indexed disk stores ask by RequestKeysOf first and fall back to
// CoarseRequestKeyOf (streamed, keeping only the winner) before concluding a
// call was never recorded.
func CoarseRequestKeyOf(method, path string) string {
	return requestKeyNorm(method, path)
}

// RequestKeysOf are the request keys (models.RequestKeys) an HTTP call made
// with method to path asks the agent's disk store by: with amzTarget, the
// lines of its X-Amz-Target joined by ",". loose, when keploy.yml's noise
// reaches the path or the target, asks by the shape key alone. A parser that
// matches HTTP calls of its own (enterprise's SQS) asks by them too, with
// loose set when its comparison does not hold the path and target to the
// recording's.
func RequestKeysOf(method, path, amzTarget string, loose bool) []string {
	segs := pathSegments(path)
	if loose {
		return []string{requestKeyShape(method, len(segs))}
	}
	return []string{requestKeyExact(method, segs, amzTarget), requestKeyLearned(method, len(segs))}
}

// loose reports whether keploy.yml's noise reaches a call's path or its
// X-Amz-Target (RequestKeysOf).
func (n strictNoise) loose() bool {
	_, targetPats := n.headerPats[strings.ToLower(amzTargetHeader)]
	return len(n.url) > 0 || n.header[strings.ToLower(amzTargetHeader)] || targetPats
}

// recordedRequestKeys are a recorded HTTP mock's request keys
// (RequestKeysOf); none for one with no request.
func recordedRequestKeys(m *models.Mock) []string {
	return requestKeysIn(m, provenswitch.ExactMatching())
}

// requestKeysIn is recordedRequestKeys as the proven switch, set as proven
// says, reads m: a read of the application's clock the learn step learned in
// m's path or target counts only with it on (clocksOf).
func requestKeysIn(m *models.Mock, proven bool) []string {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil
	}
	r := m.Spec.HTTPReq
	method, path, fastOK := fastIndexedRequest(m)
	if !fastOK {
		path, _ = recordedURL(r)
		method = string(r.Method)
	}
	segs := pathSegments(path)
	// The target as headerDiffs reads it: of the header's spellings, the
	// first in sorted order (zero-alloc single-pass scan).
	target, targetKey, hasTarget := "", "", false
	for name, val := range r.Header {
		if strings.EqualFold(name, amzTargetHeader) {
			if !hasTarget || name < targetKey {
				targetKey, target, hasTarget = name, val, true
			}
		}
	}
	// A read of the application's clock learned in the path or the target
	// is a value made anew each run there, filed as learned noise is.
	var clocks map[string]models.ClockOffset
	if proven {
		clocks = m.Spec.Clocks
	}
	learned := false
	if len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0 || len(clocks) > 0 {
		var checker *util.NoiseChecker
		if len(m.Noise) > 0 {
			checker = util.NewNoiseChecker(m.Noise)
		}
		k := strictKnown{learned: m.Spec.ReqBodyNoise, values: checker, mockNoise: m.Noise, clocks: clocks}
		learned = hasTarget && (k.learnedAt("header."+strings.ToLower(amzTargetHeader), "") || k.redacted(target))
		for i := range segs {
			if learned {
				break
			}
			learned = k.learnedAt("url.path."+strconv.Itoa(i), "") || noiseHasURLLiteral(m.Noise, segs[i])
		}
	}
	if !learned && hasVariables(m) {
		learned = variableKeyed(m, len(segs))
	}
	var norm string
	if !learned {
		norm = requestKeyNorm(method, path)
	}
	capKeys := 2
	if norm != "" {
		capKeys = 3
	}
	keys := make([]string, 0, capKeys)
	keys = append(keys, requestKeyShape(method, len(segs)))
	if learned {
		keys = append(keys, requestKeyLearned(method, len(segs)))
	} else {
		keys = append(keys, requestKeyExact(method, segs, target))
	}
	if norm != "" {
		keys = append(keys, norm)
	}
	if startKeys := httpAppStartRequestKeys(m); len(startKeys) > 0 {
		keys = append(keys, startKeys...)
	}
	return keys
}

// variableKeyed reports whether a variable of m (variablePlaces) sits where
// the exact request key reads (one of its segs path segments, or its
// X-Amz-Target), or at a place keploy cannot read. A call of m holds a value
// made anew each run there, so m is filed under the learned key, as for
// learned noise there: filed under its recorded value, no call that carries
// another would ask for it, and the learn step's check that a call is exactly
// a recording made elsewhere (exactlyElsewhere) would pass it over.
func variableKeyed(m *models.Mock, segs int) bool {
	at, err := variablePlaces(m)
	if err != nil {
		return true
	}
	if at["header."+strings.ToLower(amzTargetHeader)] {
		return true
	}
	for i := 0; i < segs; i++ {
		if at["url.path."+strconv.Itoa(i)] {
			return true
		}
	}
	return false
}

func init() {
	models.RegisterRequestKeys(models.HTTP, recordedRequestKeys)
}

// markNotOwned makes report the miss of a call that is m, a recording the
// open view does not show (notOwnedRecording): m is its closest mock, with no
// field named as differing and no diff, since none does, and its rendered
// request is m's. The report's own diff was of the closest recording it
// compared, another one.
func markNotOwned(report *models.MockMismatchReport, m *models.Mock) {
	report.ClosestMock, report.NotOwned, report.Diff = m.Name, true, ""
	report.FieldDiffs, report.Differs, report.FieldReasons = nil, nil, nil
	report.ClosestOnAnotherRoute = false // m is this call
	report.ClosestMockReq = renderMockRequest(m.Spec.HTTPReq, m.Noise)
	report.NextSteps = notOwnedNextSteps(m.Name)
}

// markOutsideTests makes report the miss of a call, made in a test's
// window, that is m, one of the set's plain startup: recordings
// (integrations.OwnsStartup): made outside every test (in TestMain or at
// start-up) and declared by no rule, so the test is not served it. m is its
// closest, and its next steps say why it was not served, then hint, the
// keploy.yaml entry that declares the call (sessionCallHint). They keep
// nothing of the report's comparison with another recording (a drifted
// value, re-record it), which is advice about a recording the miss no
// longer names, as markNotOwned keeps none. It is no recording made
// elsewhere (NotOwned): judging moves nothing for it.
func markOutsideTests(report *models.MockMismatchReport, m *models.Mock, hint string) {
	report.ClosestMock, report.NotOwned, report.Diff = m.Name, false, ""
	report.FieldDiffs, report.Differs, report.FieldReasons = nil, nil, nil
	report.ClosestOnAnotherRoute = false // m is this call
	report.ClosestMockReq = renderMockRequest(m.Spec.HTTPReq, m.Noise)
	report.NextSteps = strings.TrimSpace(outsideTestsNextSteps(m.Name) + " " + hint)
}

// outsideTestsNextSteps says why a test's call was not served m, a plain
// startup: recording (markOutsideTests).
func outsideTestsNextSteps(name string) string {
	return fmt.Sprintf("This request is %s, a recording made outside every test (in TestMain or at start-up), which keploy does not answer a test's call with: a test is served a recording made outside every test only for a call a keploy.yaml sessionCalls entry names exactly, by its method and whole path, and an answer given otherwise could hide a bug.", name)
}

// notOwnedNextSteps says what a miss on a call that is a recording the open
// view does not show (notOwnedRecording) likely means, and what to do.
func notOwnedNextSteps(name string) string {
	return fmt.Sprintf("This request is %s, which keploy recorded where this replay did not make it: in another test's window, or between tests after a test this replay had not reached. A call the application makes on its own (a queue consumer, a scheduler) falls in whichever window its timing puts it in. keploy record's judging reads this miss and moves %s to the test set's worker scope (mappings.yaml worker:), which answers it wherever the replay makes it from its place on; record again if this replay was not keploy record's.", name, name)
}
