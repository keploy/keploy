package replay

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// The per-test verdict of the proven model for `keploy test`, under the proven
// switch: a test fails when one of its calls got no recorded answer (a miss),
// or when it did not make a call it recorded (an unconsumed test mock). A test
// mock is a data-plane mock in the test's mapping (models.Mock.IsProtocolPhase
// says which are not), so eligibility is what the test recorded and not
// DeriveLifetime's tier, which leaves every untagged HTTP, SQL and Generic mock
// unchecked. With the switch off every function here keeps today's behaviour.

// assertTestMocks reports whether a test whose test mock went unconsumed is
// FAILED rather than demoted or passed: opted into with --assert-dependencies,
// and always under the proven switch.
func (r *Replayer) assertTestMocks() bool {
	return r.config.Test.AssertDependencies || provenswitch.On()
}

// mocksCanFailTests reports whether mock/dependency differences themselves can
// fail a test in this run (strict / proven / assert-dependencies /
// schema-noise-strict mode). In default mode response-only failures keep
// neutral response-diff wording unless a test actually failed with
// models.CallUnmatched (see callUnmatchedBySetID in replay.go).
func (r *Replayer) mocksCanFailTests() bool {
	return provenswitch.On() || r.config.Test.AssertDependencies || r.config.Test.NoiseStrict()
}

// excludedFromTestMockAssertion reports whether a loaded mock is left out of
// the per-test consumed-vs-expected assertion by name: a reusable-tier mock
// today, and only a protocol-phase mock under the proven switch. An answer
// the client never read (models.Mock.IsUndelivered) is left out under both:
// no replay serves it, so no test makes the call it recorded. A recorded HTTP
// mock now answered by an egress passthrough rule (models.Mock.AnsweredByPassThrough)
// is left out under both too: decodeHTTP short-circuits matching calls without
// consuming the mock, while respecting any user {id, mode:"off"} override.
func excludedFromTestMockAssertion(m *models.Mock, passThroughPorts, passThroughHosts []models.PassThroughRule) bool {
	if m.AnsweredByPassThrough(passThroughPorts, passThroughHosts) {
		return true
	}
	if provenswitch.On() {
		return m.OutsideTestScopes()
	}
	return m.IsUndelivered() || isReusableTierMock(m)
}

// unconsumedTestMocks is, under the proven switch, how many test mocks a test
// owns and those it did not consume, by name and kind, in recorded order. It is for
// the streaming pass; the main loop asks the same question through
// mockSetMismatch and buildDepResults. armed is whether the per-test mapping
// was in force on the agent: without it nothing is attributable to one test.
// With the switch off, or unarmed, a test owns nothing here.
func unconsumedTestMocks(armed bool, expected []models.MockEntry, consumed []models.MockState, kinds map[string]models.Kind, excluded map[string]bool) (int, []models.UnconsumedMock) {
	if !provenswitch.On() || !armed {
		return 0, nil
	}
	eligible := eligibleExpectedEntries(expected, kinds, excluded)
	got := make(map[string]bool, len(consumed))
	for _, m := range consumed {
		if !excluded[m.Name] && !consumedOutsideAssertion(m) {
			got[m.Name] = true
		}
	}
	var missing []models.UnconsumedMock
	for _, m := range eligible {
		if !got[m.Name] {
			missing = append(missing, models.UnconsumedMock{Name: m.Name, Kind: m.Kind})
		}
	}
	return len(eligible), missing
}

// namesOf is the names of ms, in order.
func namesOf(ms []models.UnconsumedMock) []string {
	names := make([]string, len(ms))
	for i, m := range ms {
		names[i] = m.Name
	}
	return names
}

// testMocksUnknown reports whether, under the proven switch, a test that owns
// test mocks has no verdict because what it consumed could not be read. Its
// test set is then not judged, rather than the test passing on evidence that
// was never seen.
func testMocksUnknown(armed bool, owned int, fetchErr error) bool {
	return provenswitch.On() && armed && owned > 0 && fetchErr != nil
}

// failTestsWithMisses fails, under the proven switch, every test that would
// otherwise pass or be demoted while one of its calls got no recorded answer,
// and names them. Production RunTestSet calls failTestsWithMissesForPlan.
func failTestsWithMisses(results []models.TestResult) []string {
	return failTestsWithMissesForPlanWith(nil, results, nil, nil, nil, provenswitch.ExactMatching())
}

func failTestsWithMissesForPlan(plan *exactPlan, results []models.TestResult, consumers map[string][]string, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo) []string {
	return failTestsWithMissesForPlanWithCtx(context.Background(), plan, results, consumers, totalConsumed, lookup, provenswitch.ExactMatching())
}

func failTestsWithMissesForPlanWith(plan *exactPlan, results []models.TestResult, consumers map[string][]string, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo, exactMatching bool) []string {
	return failTestsWithMissesForPlanWithCtx(context.Background(), plan, results, consumers, totalConsumed, lookup, exactMatching)
}

func failTestsWithMissesForPlanWithCtx(ctx context.Context, plan *exactPlan, results []models.TestResult, consumers map[string][]string, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo, exactMatching bool) []string {
	if !provenswitch.On() && !exactMatching {
		return nil
	}
	if !provenswitch.On() && plan == nil {
		return nil
	}
	consumed := func(name string) bool {
		if name == "" {
			return false
		}
		if _, ok := totalConsumed[name]; ok {
			return true
		}
		return len(consumers[name]) > 0
	}
	// Track the last result row index per TestCaseID so historical earlier
	// RetryPassing cycle rows are never retroactively flipped once a later
	// cycle row exists for the same test.
	lastIdx := make(map[string]int, len(results))
	for i := range results {
		lastIdx[results[i].TestCaseID] = i
	}
	var failed []string
	for i := range results {
		r := &results[i]
		if r.Status != models.TestStatusPassed && r.Status != models.TestStatusObsolete {
			continue
		}
		if !provenswitch.On() && lastIdx[r.TestCaseID] != i {
			continue
		}
		var fail bool
		if provenswitch.On() {
			fail = dataPlaneMisses(r.FailureInfo.UnmatchedCalls) > 0
		} else if len(r.FailureInfo.UnmatchedCalls) > 0 {
			fail = recordedValueMismatchCountWithCtx(ctx, plan, r.TestCaseID, r.FailureInfo.UnmatchedCalls, consumed, lookup) > 0
		}
		if fail {
			r.Status = models.TestStatusFailed
			missCategory(r)
			failed = append(failed, r.TestCaseID)
		}
	}
	return failed
}

// recordedValueMismatchCountForTest evaluates the counterpart rule for one
// test at its end using the single shared gate:
//  1. the test ran alone (not concurrent by mapping groups or recorded windows)
//     and did not consume a PII-masked answer (plan.isPIIMaskedRelaxed),
//  2. the closest recording is owned by this test, not a worker/background
//     recording, and still free (did not answer another call of this test),
//  3. exactly one such free owned recording of the same call is left,
//  4. an unexcused non-changing value differs on that counterpart.
func recordedValueMismatchCountForTest(plan *exactPlan, testName string, calls []models.UnmatchedCall, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo) int {
	return recordedValueMismatchCountForTestCtx(context.Background(), plan, testName, calls, totalConsumed, lookup)
}

func recordedValueMismatchCountForTestCtx(ctx context.Context, plan *exactPlan, testName string, calls []models.UnmatchedCall, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo) int {
	if plan == nil || len(calls) == 0 {
		return 0
	}
	consumed := func(name string) bool {
		if name == "" {
			return false
		}
		_, ok := totalConsumed[name]
		return ok
	}
	return recordedValueMismatchCountWithCtx(ctx, plan, testName, calls, consumed, lookup)
}

// counterpartDisplayKey returns the canonical recorded-request call key for
// mock name from lookup (built via models.MockCallKey). Returns "" when no key
// can be built from the recorded request (unclear -> report notice, never red).
func counterpartDisplayKey(name string, lookup map[string]mockDisplayInfo) string {
	info, ok := lookup[name]
	if !ok {
		return ""
	}
	return info.callKeyOf()
}

// canShareCallKeyProtocol reports whether a recording with lookup protocol
// could produce a canonical call key matching closestKey's protocol prefix.
// Unknown or generic protocols return true so no valid match is ever skipped.
// setProtocolsAllOff reports whether the loaded set holds at least one
// non-excluded recording and ZERO recordings whose protocol is enabled in
// provenswitch.ExactMatchingFor. When true, the replay runs v3.13.23's
// window-based path verbatim.
func setProtocolsAllOff(logger *zap.Logger, filtered, unfiltered []*models.Mock, skippedKinds map[string]models.Kind, skippedWindowed []models.WindowedMock) bool {
	hasAny := false
	noteUnknown := func(kind models.Kind) {
		if provenswitch.NoteUnknownProtocol(string(kind)) && logger != nil {
			logger.Debug("protocol not listed in strict exact-matching table; using legacy replay behavior",
				zap.String("kind", string(kind)))
		}
	}
	for _, list := range [][]*models.Mock{filtered, unfiltered} {
		for _, mk := range list {
			if mk == nil || models.ExcludedFromDependencyAssertion(mk.Kind) {
				continue
			}
			hasAny = true
			if models.MockExactMatching(mk) {
				return false
			}
			noteUnknown(mk.Kind)
		}
	}
	for _, k := range skippedKinds {
		if k == "" || models.ExcludedFromDependencyAssertion(k) {
			continue
		}
		hasAny = true
		if provenswitch.ExactMatchingFor(string(k)) {
			return false
		}
		noteUnknown(k)
	}
	for _, w := range skippedWindowed {
		if w.Kind == "" || models.ExcludedFromDependencyAssertion(w.Kind) {
			continue
		}
		hasAny = true
		if provenswitch.ExactMatchingFor(string(w.Kind)) {
			return false
		}
		noteUnknown(w.Kind)
	}
	return hasAny
}

// callProtocolExactMatching reports whether strict counterpart verdicts apply
// to call c under provenswitch.ExactMatchingFor. Calls whose closest recording
// or call protocol resolves to an OFF protocol return false. Synthetic test
// calls carrying no protocol metadata default to true.
func callProtocolExactMatching(c models.UnmatchedCall, lookup map[string]mockDisplayInfo) bool {
	if c.ClosestMock != "" && lookup != nil {
		if info, ok := lookup[c.ClosestMock]; ok {
			if info.exactProtocol != "" {
				return provenswitch.ExactMatchingFor(info.exactProtocol)
			}
			if info.protocol != "" {
				if canon := provenswitch.CanonicalProtocol(info.protocol); canon != "" {
					return provenswitch.ExactMatchingFor(canon)
				}
			}
		}
	}
	if c.Protocol != "" {
		if canon := provenswitch.CanonicalProtocol(c.Protocol); canon != "" {
			return provenswitch.ExactMatchingFor(canon)
		}
	}
	return true
}

func canShareCallKeyProtocol(closestKey, protocol string) bool {
	if protocol == "" {
		return true
	}
	sep := strings.IndexByte(closestKey, '|')
	if sep <= 0 {
		return true
	}
	prefix := closestKey[:sep]
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "http":
		return prefix == "http" || prefix == "sqs"
	case "http2":
		return prefix == "http2" || prefix == "sqs"
	case "grpc":
		return prefix == "grpc"
	case "mysql":
		return prefix == "mysql"
	case "postgres", "postgresv2", "postgresv3":
		return prefix == "postgres"
	case "mongo":
		return prefix == "mongo"
	case "redis":
		return prefix == "redis"
	case "kafka":
		return prefix == "kafka"
	case "sqs":
		return prefix == "sqs" || prefix == "http" || prefix == "http2"
	case "pulsar":
		return prefix == "pulsar"
	default:
		return true
	}
}

func recordedValueMismatchCountWith(plan *exactPlan, testName string, calls []models.UnmatchedCall, isConsumed func(string) bool, lookup map[string]mockDisplayInfo) int {
	return recordedValueMismatchCountWithCtx(context.Background(), plan, testName, calls, isConsumed, lookup)
}

func recordedValueMismatchCountWithCtx(ctx context.Context, plan *exactPlan, testName string, calls []models.UnmatchedCall, isConsumed func(string) bool, lookup map[string]mockDisplayInfo) int {
	if plan == nil || len(calls) == 0 {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}
	if plan.isConcurrentTest(testName) || plan.isPIIMaskedRelaxed(testName) {
		return 0
	}
	cacheKey := func(name, key string) {
		if plan.callKeyCache == nil {
			plan.callKeyCache = make(map[string]string)
		}
		plan.callKeyCache[name] = key
	}
	resolveMySQLPreparedOnce := func() error {
		if plan.onDiskMySQLPreparedResolved {
			return nil
		}
		if err := resolveOnDiskMySQLPreparedCallKeysCtx(ctx, plan, lookup); err != nil {
			return err
		}
		plan.onDiskMySQLPreparedResolved = true
		return nil
	}
	closestKeyOf := func(name string) (string, error) {
		if plan.callKeyCache != nil {
			if k, ok := plan.callKeyCache[name]; ok {
				return k, nil
			}
		}
		info, ok := lookup[name]
		if !ok {
			return "", nil
		}
		if info.callKey != "" {
			cacheKey(name, info.callKey)
			return info.callKey, nil
		}
		if info.onDisk == nil {
			cacheKey(name, "")
			return "", nil
		}
		res, err := info.onDisk.CallKeyContext(ctx)
		if err != nil {
			return "", err
		}
		if res.NeedsMySQLPrepared {
			if !plan.onDiskMySQLPreparedResolved {
				if err := resolveMySQLPreparedOnce(); err != nil {
					return "", err
				}
			}
			return plan.callKeyCache[name], nil
		}
		cacheKey(name, res.Key)
		return res.Key, nil
	}
	const onDiskKeyBatchSize = 64
	n := 0
	for _, c := range dataPlaneCalls(calls) {
		if ctx.Err() != nil {
			return 0
		}
		if !callProtocolExactMatching(c, lookup) {
			continue
		}
		if c.ClosestMock == "" || c.ClosestOnAnotherRoute || c.NotOwned || c.Earlier != "" || c.Concurrent != nil {
			continue
		}
		if c.Kind == models.MissOutsideTest || c.Kind == models.MissExtraCall || c.Repeat != nil {
			continue
		}
		if c.DestinationScope == models.DestinationScopeNotInComparedSet {
			continue
		}
		// Condition (a): closest recording must be this test's own, not a
		// worker/background recording, and still free (unconsumed by any test).
		if !plan.isOwnedByTest(testName, c.ClosestMock) || plan.isWorker(c.ClosestMock) || isConsumed(c.ClosestMock) {
			continue
		}
		// Check phase and field differences BEFORE building any call key so
		// calls that can never turn red never decode on-disk payloads.
		switch c.MatchPhase {
		case models.MatchPhaseVariable:
			// The parser's variable stage already identified the single
			// recorded counterpart and proved a tracked variable failed.
		case models.MatchPhaseBody, models.MatchPhaseStrict:
			// Truncated FieldDiffs (report cap maxFieldDiffs = 25) or empty
			// field-diff evidence -> unclear, keep as notice without failing.
			if len(c.FieldDiffs) >= 25 || (len(c.FieldDiffs) == 0 && len(c.Differs) == 0) {
				continue
			}
			if !hasUnexcusedCounterpartValueDiff(c) {
				continue
			}
		default:
			// no_mocks, no_schema_candidates, no_match (exhausted),
			// protocol_error, no_request, or unspecified phase -> unclear.
			continue
		}
		// Condition (b): exactly one free owned recording of the same call is
		// left for this test. When no canonical call key can be built from the
		// recorded request (closestKey == ""), keep as report notice, never red.
		closestKey, err := closestKeyOf(c.ClosestMock)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return 0
			}
			continue
		}
		if closestKey == "" {
			continue
		}
		freeSameCall := 0
		var uncachedNames []string
		var uncachedViews []*models.OnDiskView
		for _, mn := range plan.owned[testName] {
			if mn == "" || plan.isWorker(mn) || isConsumed(mn) {
				continue
			}
			if mn == c.ClosestMock {
				freeSameCall++
				if freeSameCall > 1 {
					break
				}
				continue
			}
			if plan.callKeyCache != nil {
				if k, ok := plan.callKeyCache[mn]; ok {
					if k == closestKey {
						freeSameCall++
						if freeSameCall > 1 {
							break
						}
					}
					continue
				}
			}
			info, ok := lookup[mn]
			if !ok {
				continue
			}
			if info.callKey != "" {
				cacheKey(mn, info.callKey)
				if info.callKey == closestKey {
					freeSameCall++
					if freeSameCall > 1 {
						break
					}
				}
				continue
			}
			if info.onDisk == nil {
				cacheKey(mn, "")
				continue
			}
			if !canShareCallKeyProtocol(closestKey, info.protocol) {
				continue
			}
			uncachedNames = append(uncachedNames, mn)
			uncachedViews = append(uncachedViews, info.onDisk)
		}
		siblingErr := false
		for start := 0; freeSameCall <= 1 && start < len(uncachedNames); start += onDiskKeyBatchSize {
			end := start + onDiskKeyBatchSize
			if end > len(uncachedNames) {
				end = len(uncachedNames)
			}
			results, err := models.LoadOnDiskCallKeysBatch(ctx, uncachedViews[start:end])
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return 0
				}
				siblingErr = true
				break
			}
			for j, res := range results {
				mn := uncachedNames[start+j]
				var k string
				if res.NeedsMySQLPrepared {
					if !plan.onDiskMySQLPreparedResolved {
						if err := resolveMySQLPreparedOnce(); err != nil {
							if ctx != nil && ctx.Err() != nil {
								return 0
							}
							siblingErr = true
							break
						}
					}
					k = plan.callKeyCache[mn]
				} else {
					k = res.Key
					cacheKey(mn, k)
				}
				if k == closestKey {
					freeSameCall++
					if freeSameCall > 1 {
						break
					}
				}
			}
			if siblingErr {
				break
			}
		}
		if siblingErr || freeSameCall != 1 {
			continue
		}
		n++
	}
	return n
}

// isMongoInsertCall reports whether c is a MongoDB insert command, which has
// no query/selector part (OP_MSG Type 1 document sequences carry inserted
// documents under body.docs.msgs.<idx>.*, so fields named "filter" or "q"
// there are write payload fields, not query filters).
func isMongoInsertCall(c models.UnmatchedCall) bool {
	if !strings.Contains(strings.ToLower(c.Protocol), "mongo") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(c.Command), "insert") {
		return true
	}
	s := strings.ToLower(strings.TrimSpace(c.ActualSummary))
	return s == "insert" || strings.HasPrefix(s, "insert ") || strings.HasPrefix(s, "op_msg insert ")
}

// hasUnexcusedCounterpartValueDiff reports whether c's differing fields prove
// an unexcused non-changing value difference on the same counterpart:
//   - returns false if any query/filter/selector/target path differs in a
//     non-changing entity value (asking for a different entity or target),
//   - returns false if EVERY differing field is only a changing timestamp/clock
//     or variable place (e.g. an older recording with pure query/filter clock
//     drift and zero payload diffs), or if an HTTP call differs solely in
//     request headers with zero body differences.
func hasUnexcusedCounterpartValueDiff(c models.UnmatchedCall) bool {
	if len(c.FieldDiffs) == 0 && len(c.Differs) == 0 {
		return false
	}
	mongoInsert := isMongoInsertCall(c)
	sqlRead := isSQLReadQueryCall(c)
	protoLower := strings.ToLower(strings.TrimSpace(c.Protocol))
	isHTTP := strings.Contains(protoLower, "http")
	isGRPC := strings.Contains(protoLower, "grpc")
	// Separate exact/unwrapped/bracket-collapsed keys from lossy "{}"-holed
	// models.FieldShape keys so concrete sibling keys (e.g. query.org_1 vs
	// query.ts_1) never collide through a shared "{}" hole.
	var clockExact, clockShaped map[string]bool
	for _, fr := range c.FieldReasons {
		why := strings.ToLower(fr.Why)
		if strings.Contains(why, "clock") || strings.Contains(why, "learned as a time") {
			exact, shaped := splitDiffPathKeys(fr.Field)
			for _, k := range exact {
				if clockExact == nil {
					clockExact = make(map[string]bool, len(c.FieldReasons)*2)
				}
				clockExact[k] = true
			}
			for _, k := range shaped {
				if clockShaped == nil {
					clockShaped = make(map[string]bool, len(c.FieldReasons)*2)
				}
				clockShaped[k] = true
			}
		}
	}
	var varExact, varShaped map[string]bool
	for _, vp := range c.VariablePlaces {
		exact, shaped := splitDiffPathKeys(vp)
		for _, k := range exact {
			if varExact == nil {
				varExact = make(map[string]bool, len(c.VariablePlaces)*2)
			}
			varExact[k] = true
		}
		for _, k := range shaped {
			if varShaped == nil {
				varShaped = make(map[string]bool, len(c.VariablePlaces)*2)
			}
			varShaped[k] = true
		}
	}

	seenExact := make(map[string]struct{}, len(c.FieldDiffs)*3)
	seenShaped := make(map[string]struct{}, len(c.FieldDiffs)*2)
	hasNonChangingValueDiff := false

	checkField := func(rawPath, norm string, d *models.MockFieldDiff) bool {
		if norm == "" {
			return true
		}
		if isHTTP && isHTTPHeaderDiffPath(norm) {
			// A differing operation-selecting header (X-Amz-Target, SOAPAction,
			// etc.) on the same path is another call/operation, not a changed
			// body on the same counterpart -> stay a notice.
			if isHTTPOperationHeaderDiffPath(norm) {
				return false
			}
			return true
		}
		if isGRPC && (isHTTPHeaderDiffPath(norm) || strings.HasPrefix(norm, "metadata.") || strings.HasPrefix(norm, "metadata[") || norm == "metadata") {
			return true
		}
		isQuery := isQueryPartPath(c.Protocol, norm)
		if !isQuery && sqlRead && isSQLParamOrLiteralPath(norm) {
			isQuery = true
		}
		if !isQuery && isRedisFieldAddressedCall(c) && isRedisSecondArgPath(norm) {
			isQuery = true
		}
		if mongoInsert && isQuery && !isMongoTargetPath(norm) {
			// OP_MSG insert documents carry write payload fields under
			// body.docs.msgs.<idx>.*, not query filters; target collection
			// (body.cmd.insert) and database (body.cmd.$db) still count as
			// target differences.
			isQuery = false
		}
		changing := isChangingQueryPlace(rawPath, norm, d, clockExact, clockShaped, varExact, varShaped)
		if isQuery {
			if !changing {
				return false
			}
			return true
		}
		// On non-query payload fields, a tracked variable mismatch
		// (DiffKindVariable or VariablePlaces) is a broken variable value,
		// not an excusable clock timestamp.
		if !changing || (d != nil && d.Kind == models.DiffKindVariable) || isTrackedVariablePath(rawPath, varExact, varShaped) {
			hasNonChangingValueDiff = true
		}
		return true
	}

	for i := range c.FieldDiffs {
		d := &c.FieldDiffs[i]
		rawPath := strings.TrimSpace(d.Path)
		norm := strings.ToLower(rawPath)
		exact, shaped := splitDiffPathKeys(rawPath)
		for _, k := range exact {
			seenExact[k] = struct{}{}
		}
		for _, k := range shaped {
			seenShaped[k] = struct{}{}
		}
		if !checkField(rawPath, norm, d) {
			return false
		}
	}
	for _, raw := range c.Differs {
		rawPath := strings.TrimSpace(raw)
		norm := strings.ToLower(rawPath)
		exact, shaped := splitDiffPathKeys(rawPath)
		covered := false
		for _, k := range exact {
			if _, ok := seenExact[k]; ok {
				covered = true
				break
			}
		}
		if !covered && strings.Contains(rawPath, "{}") {
			for _, k := range shaped {
				if _, ok := seenShaped[k]; ok {
					covered = true
					break
				}
			}
		}
		if covered {
			continue
		}
		if !checkField(rawPath, norm, nil) {
			return false
		}
	}
	if !hasNonChangingValueDiff {
		return false
	}
	return true
}

func isHTTPHeaderDiffPath(normPath string) bool {
	return normPath == "header" || strings.HasPrefix(normPath, "header.") || strings.HasPrefix(normPath, "header[") ||
		normPath == "headers" || strings.HasPrefix(normPath, "headers.") || strings.HasPrefix(normPath, "headers[")
}

// isHTTPOperationHeaderDiffPath reports whether a normalized header diff path
// names one of the operation-selecting headers (X-Amz-Target, SOAPAction,
// X-HTTP-Method-Override, Range, Content-Range, X-Amz-Copy-Source): a
// difference there means another operation on the same HTTP path, not a
// changed body on the same counterpart.
func isHTTPOperationHeaderDiffPath(normPath string) bool {
	segs := splitDiffSegments(normPath)
	if len(segs) < 2 {
		return false
	}
	if segs[0] != "header" && segs[0] != "headers" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(segs[1])) {
	case "x-amz-target", "soapaction", "x-http-method-override", "range", "content-range", "x-amz-copy-source":
		return true
	}
	return false
}

func isMongoTargetPath(normPath string) bool {
	segs := splitDiffSegments(normPath)
	if len(segs) < 3 || segs[0] != "body" {
		return false
	}
	rest := segs[1:]
	if rest[0] == "frames" {
		rest = rest[1:]
		if len(rest) > 0 && isIndexLikeSegment(rest[0]) {
			rest = rest[1:]
		}
	}
	if len(rest) < 2 || rest[0] != "cmd" {
		return false
	}
	switch rest[1] {
	case "$db", "find", "insert", "update", "delete", "aggregate", "count", "distinct", "findandmodify", "getmore":
		return len(rest) == 2
	}
	return false
}

// splitDiffPathKeys partitions canonical lookup keys for rawPath into:
//   - exact: lowercased raw, extended-JSON unwrapped, and riskOf bracket-
//     collapsed (.0. -> []) forms that never collapse distinct field names;
//   - shaped: models.FieldShape forms containing a "{}" hole (such as
//     "query.{}" or "body.docs.msgs[].q.seenat.{}").
func splitDiffPathKeys(rawPath string) (exact, shaped []string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return nil, nil
	}
	addUnique := func(dst *[]string, k string) {
		if k == "" {
			return
		}
		for _, existing := range *dst {
			if existing == k {
				return
			}
		}
		*dst = append(*dst, k)
	}
	addKey := func(k string) {
		if strings.Contains(k, "{}") {
			addUnique(&shaped, k)
		} else {
			addUnique(&exact, k)
		}
	}
	addVariant := func(raw string) {
		if raw == "" {
			return
		}
		norm := strings.ToLower(raw)
		addKey(norm)
		if uw := unwrapExtJSONPath(norm); uw != "" {
			addKey(uw)
		}
		if rawUW := unwrapExtJSONPathRaw(raw); rawUW != "" && rawUW != raw {
			addKey(strings.ToLower(rawUW))
			if s := strings.ToLower(models.FieldShape(rawUW)); s != "" {
				addKey(s)
			}
		}
		if s := strings.ToLower(models.FieldShape(raw)); s != "" {
			addKey(s)
			if uwS := unwrapExtJSONPath(s); uwS != "" {
				addKey(uwS)
			}
		}
	}
	addVariant(trimmed)
	if collapsed := collapseNumericIndicesToBrackets(trimmed); collapsed != "" && collapsed != trimmed {
		addVariant(collapsed)
	}
	return exact, shaped
}

// collapseNumericIndicesToBrackets rewrites dot-separated numeric path
// segments (such as "body.docs.msgs.0.q.windowCursor" or
// "body.frames.0.cmd.filter.ts") to bracket form ("body.docs.msgs[].q.windowCursor",
// "body.frames[].cmd.filter.ts"), matching mongo/v2's riskOf path syntax so
// FieldDiffs (.0.) and FieldReasons/Differs ([]) resolve to identical keys.
func collapseNumericIndicesToBrackets(rawPath string) string {
	parts := strings.Split(strings.TrimSpace(rawPath), ".")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		if isDigitsOnly(p) && len(out) > 0 {
			out[len(out)-1] += "[]"
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, ".")
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// unwrapExtJSONPathRaw strips trailing canonical extended-JSON wrapper
// segments while preserving the original casing and [] array suffixes of
// earlier segments so models.FieldShape classifies camelCase and bracketed
// paths identically to producers.
func unwrapExtJSONPathRaw(rawPath string) string {
	parts := strings.Split(strings.TrimSpace(rawPath), ".")
	segs := parts[:0]
	for _, s := range parts {
		if s != "" {
			segs = append(segs, s)
		}
	}
	end := len(segs)
	for end > 0 {
		last := strings.ToLower(segs[end-1])
		switch last {
		case "$date", "$numberlong", "$numberint", "$numberdouble", "$numberdecimal",
			"$oid", "$timestamp", "$binary", "$uuid", "$regex":
			end--
		case "t", "i":
			if end >= 2 && strings.ToLower(segs[end-2]) == "$timestamp" {
				end -= 2
				continue
			}
			return strings.Join(segs[:end], ".")
		default:
			return strings.Join(segs[:end], ".")
		}
	}
	return ""
}

// isQueryPartPath reports whether a normalized lower-case diff path lies in
// the call's query/filter/selector/key part (as opposed to write/update/body
// payload values). Recognition is scoped by protocol and structural position
// so payload fields named "key", "filter", "query", or "q" in HTTP/gRPC/broker
// request bodies or MongoDB update/insert documents are never misclassified as
// query-part entity differences.
func isQueryPartPath(protocol, normPath string) bool {
	if normPath == "" {
		return false
	}
	proto := strings.ToLower(strings.TrimSpace(protocol))
	isSQL := strings.Contains(proto, "sql") || strings.Contains(proto, "postgres") || strings.Contains(proto, "pg")
	isHTTP := strings.Contains(proto, "http")
	isGRPC := strings.Contains(proto, "grpc")
	isRedis := strings.Contains(proto, "redis") || strings.Contains(proto, "memcache")
	isMongo := strings.Contains(proto, "mongo")

	if isHTTP {
		return isHTTPQueryPartPath(normPath)
	}
	if isRedis {
		return isRedisQueryPartPath(normPath)
	}
	if isMongo {
		return isMongoQueryPartPath(normPath)
	}
	if isSQL {
		return isSQLQueryPartPath(normPath)
	}
	if isGRPC {
		return normPath == "method" || normPath == "path" || normPath == "host"
	}

	// Unknown or other protocol (e.g. Pulsar, Kafka, SQS, Generic): accept
	// only unambiguous transport/route/explicit-Mongo-filter paths, never
	// generic body.key or body.query payload fields.
	return isHTTPQueryPartPath(normPath) || isStrictMongoFilterPath(normPath)
}

func isSQLReadQueryCall(c models.UnmatchedCall) bool {
	proto := strings.ToLower(strings.TrimSpace(c.Protocol))
	if !strings.Contains(proto, "sql") && !strings.Contains(proto, "postgres") && !strings.Contains(proto, "pg") {
		return false
	}
	for _, raw := range []string{c.Command, c.ActualSummary} {
		tokens := strings.Fields(strings.ToLower(strings.TrimSpace(raw)))
		for len(tokens) > 0 {
			switch tokens[0] {
			case "com_query", "com_stmt_execute", "com_stmt_prepare", "query", "execute", "parse", "bind":
				tokens = tokens[1:]
				continue
			}
			break
		}
		if len(tokens) == 0 {
			continue
		}
		kw := strings.TrimLeft(tokens[0], "(")
		switch kw {
		case "select", "show", "describe", "desc", "explain", "with":
			return true
		case "insert", "update", "delete", "replace", "merge", "upsert":
			return false
		}
	}
	return false
}

func isRedisFieldAddressedCall(c models.UnmatchedCall) bool {
	proto := strings.ToLower(strings.TrimSpace(c.Protocol))
	if !strings.Contains(proto, "redis") && !strings.Contains(proto, "memcache") {
		return false
	}
	for _, raw := range []string{c.Command, c.ActualSummary} {
		fields := strings.Fields(strings.ToLower(strings.TrimSpace(raw)))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "hget", "hexists", "hdel", "hgetall", "hmget", "hset", "hsetnx",
			"hincrby", "hincrbyfloat", "sismember", "zscore", "zrank",
			"zrevrank", "zrem", "lindex", "json.get", "json.set":
			return true
		}
	}
	return false
}

func isRedisSecondArgPath(normPath string) bool {
	return normPath == "args.1" || strings.HasPrefix(normPath, "args.1.") || strings.HasPrefix(normPath, "args.1[") ||
		normPath == "args[1]" || strings.HasPrefix(normPath, "args[1].")
}

func isTrackedVariablePath(rawPath string, varExact, varShaped map[string]bool) bool {
	if len(varExact) == 0 && len(varShaped) == 0 {
		return false
	}
	exactKeys, shapedKeys := splitDiffPathKeys(rawPath)
	return hasAnyKeyIn(varExact, exactKeys) || (hasAnyKeyIn(varShaped, shapedKeys) && strings.Contains(rawPath, "{}"))
}

func isSQLParamOrLiteralPath(normPath string) bool {
	return normPath == "body.query.literals" || strings.HasPrefix(normPath, "body.query.literals.") || strings.HasPrefix(normPath, "body.query.literals[") ||
		normPath == "body.params" || strings.HasPrefix(normPath, "body.params.") || strings.HasPrefix(normPath, "body.params[") ||
		normPath == "body.parameters" || strings.HasPrefix(normPath, "body.parameters.") || strings.HasPrefix(normPath, "body.parameters[")
}

func isSQLQueryPartPath(normPath string) bool {
	return normPath == "method" || normPath == "path" ||
		normPath == "body.query.template" || strings.HasPrefix(normPath, "body.query.template.")
}

func isHTTPQueryPartPath(normPath string) bool {
	return normPath == "method" || normPath == "path" ||
		normPath == "url.path" || strings.HasPrefix(normPath, "url.path.") || strings.HasPrefix(normPath, "url.path[") ||
		normPath == "query" || strings.HasPrefix(normPath, "query.") || strings.HasPrefix(normPath, "query[") ||
		normPath == "url.query" || strings.HasPrefix(normPath, "url.query.") || strings.HasPrefix(normPath, "url.query[")
}

func isRedisQueryPartPath(normPath string) bool {
	return normPath == "cmd" || normPath == "command" ||
		normPath == "key" || strings.HasPrefix(normPath, "key.") || strings.HasPrefix(normPath, "key[") ||
		normPath == "body.key" || strings.HasPrefix(normPath, "body.key.") || strings.HasPrefix(normPath, "body.key[") ||
		normPath == "field" || strings.HasPrefix(normPath, "field.") || strings.HasPrefix(normPath, "field[") ||
		normPath == "body.field" || strings.HasPrefix(normPath, "body.field.") || strings.HasPrefix(normPath, "body.field[") ||
		normPath == "args.0" || strings.HasPrefix(normPath, "args.0.") || strings.HasPrefix(normPath, "args.0[") ||
		normPath == "args[0]" || strings.HasPrefix(normPath, "args[0].")
}

// isStrictMongoFilterPath matches unambiguous MongoDB OP_MSG filter/match
// positions (excluding bare body.query which non-Mongo protocols may use for
// payload fields).
func isStrictMongoFilterPath(normPath string) bool {
	return matchMongoSegments(splitDiffSegments(normPath), false)
}

// isMongoQueryPartPath matches only structural MongoDB filter/selector/match
// positions (never update payloads u.* or insert documents.*). Supports both
// indexed paths (.0.) and JSONFieldDiffs array paths ([]), as well as
// multi-frame OP_MSG batches under body.frames.<idx>.*.
func isMongoQueryPartPath(normPath string) bool {
	return matchMongoSegments(splitDiffSegments(normPath), true)
}

func matchMongoSegments(segs []string, allowRootAndOPQuery bool) bool {
	if len(segs) == 0 {
		return false
	}
	if allowRootAndOPQuery && (segs[0] == "q" || segs[0] == "filter" || segs[0] == "query") {
		return true
	}
	if segs[0] != "body" || len(segs) < 2 {
		return false
	}
	rest := segs[1:]
	// Unwrap multi-frame batch prefix: body.frames.<idx>.* or body.frames[].*
	if rest[0] == "frames" {
		rest = rest[1:]
		if len(rest) > 0 && isIndexLikeSegment(rest[0]) {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return false
		}
	}
	// OP_QUERY: body.query.*
	if rest[0] == "query" {
		return allowRootAndOPQuery
	}
	// OP_MSG single command:
	//   body.cmd.filter.*
	//   body.cmd.query.*
	//   body.cmd.updates[.<idx>].q.*
	//   body.cmd.deletes[.<idx>].q.*
	//   body.cmd.pipeline[.<idx>].$match.*
	//   body.cmd.ops[.<idx>].filter.*
	if rest[0] == "cmd" && len(rest) >= 2 {
		switch rest[1] {
		case "filter", "query", "$db", "getmore", "key":
			return true
		case "find", "insert", "update", "delete", "aggregate", "count", "distinct", "findandmodify":
			return len(rest) == 2
		case "updates", "deletes":
			return hasOptionalIndexThen(rest[2:], "q")
		case "pipeline":
			return hasOptionalIndexThen(rest[2:], "$match", "$geonear")
		case "ops":
			return hasOptionalIndexThen(rest[2:], "filter", "q")
		}
		return false
	}
	// OP_MSG single document sequence: update/delete sequences carry selectors
	// under body.docs.msgs[.<idx>].q.* (insert sequences carry document payloads,
	// never filters).
	if rest[0] == "docs" && len(rest) >= 3 && rest[1] == "msgs" {
		return hasOptionalIndexThen(rest[2:], "q")
	}
	// OP_MSG multi-sequence (e.g. bulkWrite): body.seqs.<identifier>.msgs[.<idx>].{q|filter}.*
	// keyed by section identifier string ("ops", "updates", "deletes") — never
	// "documents" or "nsinfo".
	if rest[0] == "seqs" && len(rest) >= 4 && rest[2] == "msgs" {
		switch rest[1] {
		case "updates", "deletes":
			return hasOptionalIndexThen(rest[3:], "q")
		case "ops", "{}", "*":
			return hasOptionalIndexThen(rest[3:], "q", "filter")
		default:
			if isDigitsOnly(rest[1]) {
				return hasOptionalIndexThen(rest[3:], "q", "filter")
			}
		}
	}
	return false
}

func isIndexLikeSegment(seg string) bool {
	if seg == "{}" || seg == "*" {
		return true
	}
	if seg == "" {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func hasOptionalIndexThen(segs []string, targets ...string) bool {
	if len(segs) == 0 {
		return false
	}
	head := segs[0]
	if isIndexLikeSegment(head) {
		if len(segs) < 2 {
			return false
		}
		head = segs[1]
	}
	for _, t := range targets {
		if head == t {
			return true
		}
	}
	return false
}

func splitDiffSegments(normPath string) []string {
	repl := strings.NewReplacer("[", ".", "]", ".")
	parts := strings.Split(repl.Replace(normPath), ".")
	out := parts[:0]
	for _, s := range parts {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// unwrapExtJSONPath strips trailing canonical extended-JSON wrapper segments
// ($date, $numberlong, $numberint, $oid, $timestamp.t, etc.) so wrapped
// FieldDiffs paths match unwrapped Differs/FieldReasons paths.
func unwrapExtJSONPath(normPath string) string {
	segs := splitDiffSegments(normPath)
	end := len(segs)
	for end > 0 {
		last := segs[end-1]
		switch last {
		case "$date", "$numberlong", "$numberint", "$numberdouble", "$numberdecimal",
			"$oid", "$timestamp", "$binary", "$uuid", "$regex":
			end--
		case "t", "i":
			if end >= 2 && segs[end-2] == "$timestamp" {
				end -= 2
				continue
			}
			return strings.Join(segs[:end], ".")
		default:
			return strings.Join(segs[:end], ".")
		}
	}
	return ""
}

// isExtJSONDatePath reports whether normPath carries a canonical BSON date or
// timestamp extended-JSON wrapper ($date or $timestamp).
func isExtJSONDatePath(normPath string) bool {
	for _, s := range splitDiffSegments(normPath) {
		if s == "$date" || s == "$timestamp" {
			return true
		}
	}
	return false
}

// stripTypedDiffPrefix removes a DiffKindTypeChanged "<type>: " prefix (such
// as "string: (redacted)" or "string: 2026-12-23T01:00:00Z" emitted by
// pkg/matcher/risk.go and pkg/agent/proxy/integrations/mismatch/redact.go).
func stripTypedDiffPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, ": "); idx > 0 && idx < 16 {
		switch strings.ToLower(s[:idx]) {
		case "string", "number", "int", "int32", "int64", "float", "float64",
			"bool", "boolean", "object", "array", "null", "bytes", "date", "timestamp":
			return strings.TrimSpace(s[idx+2:])
		}
	}
	return s
}

func isRedactedDiffValue(raw string) bool {
	s := strings.ToLower(strings.Trim(stripTypedDiffPrefix(raw), `"'`))
	switch s {
	case "(redacted)", "(masked)", "<redacted>", "[redacted]", "redacted", "***", "<masked>", "[masked]":
		return true
	}
	return strings.HasPrefix(s, "(redacted") || strings.HasPrefix(s, "<redacted") || strings.HasPrefix(s, "[redacted")
}

func hasAnyKeyIn(m map[string]bool, keys []string) bool {
	if len(m) == 0 {
		return false
	}
	for _, k := range keys {
		if m[k] {
			return true
		}
	}
	return false
}

// isVariableURLPathDiff reports whether a "path" diff is fully explained by
// URL path variable places (e.g. "url.path[1]"). When Expected and Actual are
// present, every differing non-empty slash segment must be named in varPlaces
// so an unrelated entity segment (e.g. /orgs/globex/orders/999 vs
// /orgs/acme/orders/123 when only url.path[3] is a variable) still counts as
// an entity difference.
func isVariableURLPathDiff(normPath string, d *models.MockFieldDiff, varExact map[string]bool) bool {
	if normPath != "path" || len(varExact) == 0 {
		return false
	}
	hasAnyPathVar := false
	for k := range varExact {
		if k == "url.path" || strings.HasPrefix(k, "url.path[") || strings.HasPrefix(k, "url.path.") {
			hasAnyPathVar = true
			break
		}
	}
	if !hasAnyPathVar {
		return false
	}
	if d == nil || (d.Expected == "" && d.Actual == "") || isRedactedDiffValue(d.Expected) || isRedactedDiffValue(d.Actual) {
		return true
	}
	expSegs := splitURLPathSegments(d.Expected)
	actSegs := splitURLPathSegments(d.Actual)
	if len(expSegs) != len(actSegs) {
		return false
	}
	diffed := false
	for i := range expSegs {
		if expSegs[i] == actSegs[i] {
			continue
		}
		diffed = true
		kBracket := fmt.Sprintf("url.path[%d]", i)
		kDot := fmt.Sprintf("url.path.%d", i)
		if !varExact[kBracket] && !varExact[kDot] && !varExact["url.path"] {
			return false
		}
	}
	return diffed
}

func splitURLPathSegments(raw string) []string {
	s := strings.Trim(stripTypedDiffPrefix(raw), `"'`)
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	s = strings.Trim(s, "/")
	if s == "" {
		return nil
	}
	return strings.Split(s, "/")
}

// isPlausiblyTimeBearingDiff reports whether a field matched only via a lossy
// "{}"-holed FieldShape clock reason (e.g. "query.{}" or "body.docs.msgs[].q.{}")
// is plausibly time-bearing (not a concrete sibling entity value like "acme"
// vs "globex").
func isPlausiblyTimeBearingDiff(normPath string, d *models.MockFieldDiff) bool {
	if isExtJSONDatePath(normPath) || isTimeNamedQueryPath(normPath) {
		return true
	}
	if d == nil || (d.Expected == "" && d.Actual == "") || isRedactedDiffValue(d.Expected) || isRedactedDiffValue(d.Actual) {
		return true
	}
	return looksLikeTimeOrDateValue(d.Expected) || looksLikeTimeOrDateValue(d.Actual)
}

func looksLikeTimeOrDateValue(raw string) bool {
	if looksLikeTimestampValue(raw) {
		return true
	}
	s := strings.Trim(stripTypedDiffPrefix(raw), `"'`)
	for _, layout := range []string{"2006-01-02", "2006/01/02", "15:04:05", "15:04:05.999999999"} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

// isChangingQueryPlace is the single decision function for both FieldDiffs
// (d != nil) and Differs (d == nil): it reports whether a query/filter/path
// difference is a changing value (tracked variable or clock/timestamp) rather
// than a different entity.
func isChangingQueryPlace(rawPath, normPath string, d *models.MockFieldDiff, clockExact, clockShaped, varExact, varShaped map[string]bool) bool {
	if d != nil && (d.Kind == models.DiffKindMissingInLive || d.Kind == models.DiffKindMissingInMock) {
		return false
	}
	exactKeys, shapedKeys := splitDiffPathKeys(rawPath)
	if (d != nil && d.Kind == models.DiffKindVariable) ||
		hasAnyKeyIn(varExact, exactKeys) ||
		hasAnyKeyIn(clockExact, exactKeys) ||
		isVariableURLPathDiff(normPath, d, varExact) {
		return true
	}
	if hasAnyKeyIn(clockShaped, shapedKeys) && isPlausiblyTimeBearingDiff(normPath, d) {
		return true
	}
	if hasAnyKeyIn(varShaped, shapedKeys) && strings.Contains(rawPath, "{}") {
		return true
	}
	if isExtJSONDatePath(normPath) {
		return true
	}
	if d != nil && (d.Expected != "" || d.Actual != "") && !isRedactedDiffValue(d.Expected) && !isRedactedDiffValue(d.Actual) {
		return looksLikeTimestampValue(d.Expected) && looksLikeTimestampValue(d.Actual)
	}
	return isTimeNamedQueryPath(normPath)
}

func isTimeNamedQueryPath(normPath string) bool {
	segs := splitDiffSegments(normPath)
	if len(segs) == 0 {
		return false
	}
	// Strip trailing extended-JSON wrappers and MongoDB query comparison
	// operators ($lt, $lte, $gt, $gte, $eq, $ne, $in, $nin, $not) so
	// q.selfHostedSeenAt.$lt resolves to the semantic field selfhostedseenat.
	end := len(segs)
	for end > 0 {
		last := segs[end-1]
		switch last {
		case "$date", "$timestamp", "$numberlong", "$numberint", "$numberdouble", "$numberdecimal",
			"$oid", "$binary", "$uuid", "$regex",
			"$lt", "$lte", "$gt", "$gte", "$eq", "$ne", "$in", "$nin", "$not",
			"value":
			end--
		case "t", "i":
			if end >= 2 && segs[end-2] == "$timestamp" {
				end -= 2
				continue
			}
			goto doneStrip
		default:
			goto doneStrip
		}
	}
doneStrip:
	if end == 0 {
		return false
	}
	leaf := segs[end-1]
	switch leaf {
	case "timestamp", "ts",
		"starttime", "start_time", "endtime", "end_time",
		"startdate", "start_date", "enddate", "end_date",
		"createdat", "created_at", "updatedat", "updated_at",
		"deletedat", "deleted_at", "startedat", "started_at",
		"endedat", "ended_at", "sentat", "sent_at",
		"seenat", "seen_at", "expiresat", "expires_at",
		"expiredat", "expired_at", "lastseen", "last_seen",
		"lastseenat", "last_seen_at":
		return true
	}
	return strings.HasSuffix(leaf, "seenat") ||
		strings.HasSuffix(leaf, "_seen_at") ||
		strings.HasSuffix(leaf, "timestamp")
}

// looksLikeTimestampValue reports whether raw is a clock/timestamp literal
// (RFC3339/ISO-8601, RFC1123, Go time.Time.String, or 10-/13-/16-/19-digit
// modern Unix epoch timestamps). Plain IDs, ObjectIDs, UUIDs, and strings
// return false.
func looksLikeTimestampValue(raw string) bool {
	s := stripTypedDiffPrefix(raw)
	s = strings.Trim(s, `"'`)
	if s == "" {
		return false
	}
	// Unwrap only canonical extended-JSON date/timestamp object wrappers like
	// {"$date":"..."}, {"$date":{"$numberLong":"..."}}, or
	// {"$timestamp":{"t":1766538000,"i":1}}, never arbitrary JSON objects such
	// as {"company_id":"1766538000"}.
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			key := strings.ToLower(strings.Trim(strings.TrimSpace(s[1:idx]), `"'`))
			if key == "$date" || key == "$numberlong" {
				inner := strings.TrimSpace(strings.TrimSuffix(s[idx+1:], "}"))
				inner = strings.Trim(inner, `"'`)
				if inner != "" && inner != s {
					return looksLikeTimestampValue(inner)
				}
			}
			if key == "$timestamp" {
				inner := strings.TrimSpace(strings.TrimSuffix(s[idx+1:], "}"))
				if strings.HasPrefix(inner, "{") && strings.HasSuffix(inner, "}") {
					for _, pair := range strings.Split(inner[1:len(inner)-1], ",") {
						if ci := strings.Index(pair, ":"); ci >= 0 {
							pk := strings.ToLower(strings.Trim(strings.TrimSpace(pair[:ci]), `"'`))
							if pk == "t" {
								return looksLikeTimestampValue(pair[ci+1:])
							}
						}
					}
				}
			}
		}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	switch len(s) {
	case 10, 13, 16, 19:
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return false
		}
		switch len(s) {
		case 10:
			return v >= 1_500_000_000 && v <= 2_500_000_000
		case 13:
			return v >= 1_500_000_000_000 && v <= 2_500_000_000_000
		case 16:
			return v >= 1_500_000_000_000_000 && v <= 2_500_000_000_000_000
		case 19:
			return v >= 1_500_000_000_000_000_000 && v <= 2_500_000_000_000_000_000
		}
	}
	return false
}

// dataPlaneMisses counts the calls that got no recorded answer, DNS lookups
// and connections that sent nothing (models.MatchPhaseNoRequest) left out.
func dataPlaneMisses(calls []models.UnmatchedCall) int {
	return len(dataPlaneCalls(calls))
}

// verdictCounts counts a set's per-test verdicts, one per test: the results the
// set persists, after the BeforeTestResult hook has set them. A test with more
// than one result counts once, by its least favourable one, so a duplicate row
// can never make a run greener.
func verdictCounts(results []models.TestResult) (passed, failed, obsolete, ignored int) {
	// A status that is no verdict (PENDING, RUNNING, or anything a hook made
	// up) counts as failed: nothing vouches for the test.
	worst := make(map[string]models.TestStatus, len(results))
	var order []string
	for _, r := range results {
		prev, seen := worst[r.TestCaseID]
		if !seen {
			order = append(order, r.TestCaseID)
		}
		if !seen || statusRank(r.Status) > statusRank(prev) {
			worst[r.TestCaseID] = r.Status
		}
	}
	for _, id := range order {
		switch worst[id] {
		case models.TestStatusPassed:
			passed++
		case models.TestStatusObsolete:
			obsolete++
		case models.TestStatusIgnored:
			ignored++
		default:
			failed++
		}
	}
	return passed, failed, obsolete, ignored
}

// setTally is a test set's counts and status.
type setTally struct {
	success, failure, obsolete, ignored int
	status                              models.TestSetStatus
}

// tallyFromVerdicts is what the per-test verdicts, as the hook left them, make
// of a set under the proven switch: its counts and status from its result rows,
// when every test the loop scored has its row there to count (complete).
// Otherwise the loop's tally stands: a missing row cannot vouch for anything,
// and counting the rows that are there would pass a set whose failed test's
// row was lost.
func tallyFromVerdicts(loop setTally, results []models.TestResult, complete bool) setTally {
	if !complete {
		return loop
	}
	s, f, o, i := verdictCounts(results)
	return setTally{success: s, failure: f, obsolete: o, ignored: i, status: statusFromVerdicts(loop.status, f)}
}

// statusFromVerdicts is a set's status once its per-test verdicts decide it: a
// set the run judged (PASSED or FAILED) is FAILED when a test failed and PASSED
// otherwise; any other status (the app halted, keploy lost part of the run, the
// user stopped it) is kept, since no per-test verdict can vouch for the set.
// A PASSED set none of whose tests has a verdict, every one IGNORED, is made
// IGNORED at the end of the set (everyTestIgnored), once every status that
// says more (not judged, a partial run) has had its say.
func statusFromVerdicts(current models.TestSetStatus, failed int) models.TestSetStatus {
	if current != models.TestSetStatusPassed && current != models.TestSetStatusFailed {
		return current
	}
	if failed > 0 {
		return models.TestSetStatusFailed
	}
	return models.TestSetStatusPassed
}

// everyTestIgnored reports whether, under the proven switch, a set about to be
// reported PASSED verified nothing: none of its tests passed, failed or was
// obsolete, and some were IGNORED, skipped one by one or quarantined by a hook.
// Such a set is reported IGNORED, as a set the run skips whole is, and never
// PASSED (design §8.2 rule 1: a run that verified nothing does not pass; the
// run's verdict is enterprise's, which fails such a run). A set with no test
// at all is scoredNothing's. With the switch off it stays PASSED.
func everyTestIgnored(status models.TestSetStatus, passed, failed, obsolete, ignored int) bool {
	return provenswitch.On() && status == models.TestSetStatusPassed &&
		passed+failed+obsolete == 0 && ignored > 0
}

// consumedUnreadReason is the test-set report's reason for a set left unjudged
// because the mocks some of its tests consumed could not be read. It names
// the first few; each one's row is marked (FailureInfo.TestMocksUnread).
func consumedUnreadReason(tests []string) string {
	return fmt.Sprintf("not judged: the mocks that %d test(s) consumed could not be read from keploy's agent (%s), so whether each made every recorded call is unknown; check the agent's log, then run the test-set again",
		len(tests), firstNames(tests, 10))
}

// variablesUnjudgedReason is why a test set is not judged when keploy could not
// check what some tests captured against what their dependency calls carried.
func variablesUnjudgedReason(tests []string, why string) string {
	return fmt.Sprintf("not judged: keploy could not check what %d test(s) captured against what their dependency calls carried (%s): %s",
		len(tests), firstNames(tests, 10), why)
}

// firstNames joins up to n names, and says how many more there are.
func firstNames(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:n], ", "), len(names)-n)
}

// appendOnce appends name unless list holds it already (a test run again by
// a retry cycle is one test).
func appendOnce(list []string, name string) []string {
	if slices.Contains(list, name) {
		return list
	}
	return append(list, name)
}

// alsoNotJudged adds reason to why a set is not judged, keeping a reason
// already given.
func alsoNotJudged(prev, reason string) string {
	if prev == "" {
		return reason
	}
	return prev + "; " + reason
}

// vetoUnconsumedTestMock is the reason a streaming test whose mock set
// diverged is FAILED rather than demoted to OBSOLETE when one of its test
// mocks was not consumed (KEPLOY_PROVEN=1).
const vetoUnconsumedTestMock = "a recorded call of this test was not made during it (" + provenswitch.Env + "=1)"

// failOnCaptureLoss is the verdict of a test keploy's agent lost a call of, or
// of a test before it (testMisses.failsOnCaptureLoss), under the proven
// switch: the verdict of a miss (failOnMisses), FAILED and its set with it,
// whatever the response did.
func failOnCaptureLoss(o testOutcome) testOutcome {
	return failOnMisses(o)
}

// failOnMisses is the verdict of a test one of whose calls got no recorded
// answer, under the proven switch: FAILED, and its set with it, whatever the
// response did. A test already FAILED keeps the log line that says why.
func failOnMisses(o testOutcome) testOutcome {
	if o.Status == models.TestStatusFailed {
		return o
	}
	o.Status, o.FailsTestSet = models.TestStatusFailed, true
	if o.Log == mismatchLogIgnoredResponseMatched || o.Log == mismatchLogObsolete {
		// The mismatch line would say ignored or obsolete; the miss line says
		// why the test failed.
		o.Log = mismatchLogNone
	}
	return o
}

// failTestsWithCaptureLoss fails, under the proven switch, every test that
// would otherwise pass or be demoted while keploy's agent could not capture
// every call (FailureInfo.CaptureIncomplete: what testCaptureLosses charged
// it -- a taint since its test set began, so the test running at the loss and
// every later one; a failed TLS handshake only the test it happened in), adds
// CAPTURE_INCOMPLETE, and names them.
func failTestsWithCaptureLoss(results []models.TestResult) []string {
	if !provenswitch.On() {
		return nil
	}
	var failed []string
	for i := range results {
		r := &results[i]
		if len(r.FailureInfo.CaptureIncomplete) == 0 {
			continue
		}
		if r.Status == models.TestStatusPassed || r.Status == models.TestStatusObsolete {
			r.Status = models.TestStatusFailed
			failed = append(failed, r.TestCaseID)
		}
		if r.Status == models.TestStatusFailed {
			r.FailureInfo.Category = appendCategoryUnique(slices.Clone(r.FailureInfo.Category), models.CaptureIncompleteCategory)
		}
	}
	return failed
}

// failsOnCaptureLoss reports whether, under the proven switch, this read
// charges its test a capture loss that fails it whatever its answer says:
// what attachReadMockErrors writes to FailureInfo.CaptureIncomplete. The
// replay loop fails the test on it (failOnCaptureLoss), as
// failTestsWithCaptureLoss does once the set's results are in.
func (m testMisses) failsOnCaptureLoss() bool {
	if !provenswitch.On() {
		return false
	}
	judged, _ := m.lost.Split()
	return (m.lostErr == nil && len(judged) > 0) || (m.realErr == nil && len(m.realLost) > 0)
}

// anyTestLostCapture reports whether, under the proven switch, the agent lost
// a call while one of these tests ran (FailureInfo.CaptureIncomplete): the
// mocks recorded for a lost call were consumed by nobody, so the set's
// consumption is no basis for the prune or mappings.yaml.
func anyTestLostCapture(results []models.TestResult) bool {
	if !provenswitch.On() {
		return false
	}
	for i := range results {
		if len(results[i].FailureInfo.CaptureIncomplete) > 0 {
			return true
		}
	}
	return false
}

// missCategory adds UNMATCHED_CALL to a FAILED test whose call got no
// recorded answer (under the proven switch), so the report, JUnit and the
// NDJSON say why it failed.
func missCategory(r *models.TestResult) {
	if r == nil || r.Status != models.TestStatusFailed || dataPlaneMisses(r.FailureInfo.UnmatchedCalls) == 0 {
		return
	}
	r.FailureInfo.Category = appendCategoryUnique(slices.Clone(r.FailureInfo.Category), models.CallUnmatched)
}

// vetoUnmatchedCall is the reason a streaming test whose mock set diverged is
// FAILED rather than demoted to OBSOLETE when a call it made got no recorded
// answer (KEPLOY_PROVEN=1).
const vetoUnmatchedCall = "a call this test made got no recorded answer (" + provenswitch.Env + "=1)"

// vetoCaptureLoss is the reason a streaming test whose mock set diverged is
// FAILED, whatever its answer, when keploy's agent lost a call while it or a
// test before it ran (KEPLOY_PROVEN=1): not the mismatch, which does not fail
// a streaming test whose answer matched.
const vetoCaptureLoss = "keploy's agent could not capture every call while this test or a test before it ran (" + provenswitch.Env + "=1)"

// vetoUnmatchedCallSwitchOff is the reason a test whose mock set diverged is
// FAILED rather than demoted to OBSOLETE, with the proven switch off, when a
// call it made got no recorded answer: a miss is no sign its recording is out
// of date, and the demotion would turn its failure into a green run.
const vetoUnmatchedCallSwitchOff = "a call this test made got no recorded answer"

// testEvidence is the evidence against a test, as its results carried it
// before the BeforeTestResult hook ran: the calls of it no mock answered
// (data-plane only), the recorded calls it did not make, and the categories
// that name them.
type testEvidence struct {
	misses     []models.UnmatchedCall
	unconsumed []models.UnconsumedMock
	categories []models.FailureCategory
	// capture is what the agent could not capture while it or an earlier
	// test of its set ran (FailureInfo.CaptureIncomplete).
	capture models.CaptureLosses
	// templates are the template variable places (or the refusal) a FAILED
	// row of it failed on (TestResult.TemplateFailures). A row the mock
	// set's divergence demoted to OBSOLETE before the hook is no evidence:
	// it was not failed.
	templates []models.TemplateFailure
}

// hookSnapshot is what the set's results said before the hook ran, under the
// proven switch: every test, in order, its least favourable row, and the
// evidence against it. Copied, so what the hook does to the results cannot
// reach it.
type hookSnapshot struct {
	tests    []string
	rows     map[string]models.TestResult
	evidence map[string]testEvidence
}

// dataPlaneCalls are the calls of calls that are not DNS lookups, nor
// connections whose client sent nothing (models.MatchPhaseNoRequest): no call
// was made there, and a dependency's TCP health check ends the same way.
func dataPlaneCalls(calls []models.UnmatchedCall) []models.UnmatchedCall {
	var out []models.UnmatchedCall
	for _, c := range calls {
		if c.CountsAgainstTest() {
			out = append(out, c)
		}
	}
	return out
}

// statusRank orders verdicts from the most to the least favourable; a status
// that is no verdict ranks with FAILED.
func statusRank(s models.TestStatus) int {
	switch s {
	case models.TestStatusIgnored:
		return 1
	case models.TestStatusPassed:
		return 2
	case models.TestStatusObsolete:
		return 3
	default:
		return 4
	}
}

// cloneResult copies r with the slices the floor reads or restores, so the
// copy and r share nothing the hook could change.
func cloneResult(r models.TestResult) models.TestResult {
	r.FailureInfo.UnmatchedCalls = slices.Clone(r.FailureInfo.UnmatchedCalls)
	r.FailureInfo.UnconsumedMocks = slices.Clone(r.FailureInfo.UnconsumedMocks)
	r.FailureInfo.Category = slices.Clone(r.FailureInfo.Category)
	r.FailureInfo.CaptureIncomplete = slices.Clone(r.FailureInfo.CaptureIncomplete)
	r.TemplateFailures = slices.Clone(r.TemplateFailures)
	r.Answers = slices.Clone(r.Answers)
	return r
}

// snapshotEvidence takes, under the proven switch, what the set's results say
// before the hook runs (nil with the switch off).
func snapshotEvidence(results []models.TestResult) *hookSnapshot {
	if !provenswitch.On() {
		return nil
	}
	snap := &hookSnapshot{rows: make(map[string]models.TestResult), evidence: make(map[string]testEvidence)}
	for _, r := range results {
		prev, seen := snap.rows[r.TestCaseID]
		if !seen {
			snap.tests = append(snap.tests, r.TestCaseID)
		}
		if !seen || statusRank(r.Status) > statusRank(prev.Status) {
			snap.rows[r.TestCaseID] = cloneResult(r)
		}
		misses := dataPlaneCalls(r.FailureInfo.UnmatchedCalls)
		templates := failedOnTemplates(r)
		if len(misses) == 0 && len(r.FailureInfo.UnconsumedMocks) == 0 && len(r.FailureInfo.CaptureIncomplete) == 0 && len(templates) == 0 {
			continue
		}
		e := snap.evidence[r.TestCaseID]
		e.misses = append(e.misses, misses...)
		e.unconsumed = append(e.unconsumed, r.FailureInfo.UnconsumedMocks...)
		if len(e.capture) == 0 {
			e.capture = slices.Clone(r.FailureInfo.CaptureIncomplete)
		}
		if len(e.templates) == 0 {
			e.templates = slices.Clone(templates)
		}
		for _, c := range r.FailureInfo.Category {
			if c == models.CallUnmatched || c == models.DependencyMissing || c == models.CaptureIncompleteCategory ||
				(len(templates) > 0 && (c == models.TemplateVariable || c == models.TestSetRefused || c == models.TestCaseRefused)) {
				e.categories = appendCategoryUnique(e.categories, c)
			}
		}
		snap.evidence[r.TestCaseID] = e
	}
	return snap
}

// failedOnTemplates are the template variable places (or the refusal) a FAILED
// row failed on: evidence the hook cannot clear. A row that was not failed
// carries none, whatever it names.
func failedOnTemplates(r models.TestResult) []models.TemplateFailure {
	if r.Status != models.TestStatusFailed {
		return nil
	}
	return r.TemplateFailures
}

// holdEvidenceFloor holds, under the proven switch, the set's verdicts against
// what the hook (BeforeTestResult) did to them; before is what they said
// before it ran (snapshotEvidence). It returns the results, with any it put
// back, and the tests it held. Each test is decided as a whole, over all its
// rows, because the tally counts a test by its least favourable row
// (verdictCounts):
//
//   - Every test keeps a row. A test the hook removed (or whose row it renamed
//     or overwrote) is put back, as its least favourable row was, FAILED, or
//     IGNORED if every row of it was IGNORED before the hook: a hook cannot
//     make a test vanish from the tally. A row of a test that did not exist
//     before the hook is FAILED.
//   - A test with evidence against it (a call it made that no mock answered,
//     a recorded call it did not make, a call keploy's agent could not
//     capture while it or an earlier test ran, before the hook or still, or a
//     template variable place it failed on before the hook) counts
//     FAILED, unless every row of it is quarantined (IGNORED). When none of
//     its rows is FAILED, every row that is not IGNORED is set FAILED;
//     a test that has a FAILED row already counts FAILED, and its other rows
//     (a clean duplicate from an earlier cycle) are left as they are.
//   - A kind of evidence the hook cleared from every row of a test is put
//     back, with its category, on the row that carries the test's verdict.
func holdEvidenceFloor(results []models.TestResult, before *hookSnapshot) ([]models.TestResult, []string) {
	if !provenswitch.On() || before == nil {
		return results, nil
	}
	var held []string
	rowsOf := make(map[string][]int, len(results))
	for i, r := range results {
		rowsOf[r.TestCaseID] = append(rowsOf[r.TestCaseID], i)
	}
	for i := range results {
		if _, known := before.rows[results[i].TestCaseID]; !known && results[i].Status != models.TestStatusFailed {
			results[i].Status = models.TestStatusFailed
			held = appendOnce(held, results[i].TestCaseID)
		}
	}
	for _, id := range before.tests {
		if len(rowsOf[id]) > 0 {
			continue
		}
		row := cloneResult(before.rows[id])
		if row.Status != models.TestStatusIgnored {
			row.Status = models.TestStatusFailed
		}
		results = append(results, row)
		rowsOf[id] = []int{len(results) - 1}
		held = appendOnce(held, id)
	}
	for _, id := range before.tests {
		rows := rowsOf[id]
		snap := before.evidence[id]
		misses, unconsumed, capture, templates, allIgnored, failedRow := false, false, false, false, true, -1
		for _, i := range rows {
			misses = misses || dataPlaneMisses(results[i].FailureInfo.UnmatchedCalls) > 0
			unconsumed = unconsumed || len(results[i].FailureInfo.UnconsumedMocks) > 0
			capture = capture || len(results[i].FailureInfo.CaptureIncomplete) > 0
			templates = templates || len(results[i].TemplateFailures) > 0
			allIgnored = allIgnored && results[i].Status == models.TestStatusIgnored
			if failedRow < 0 && results[i].Status == models.TestStatusFailed {
				failedRow = i
			}
		}
		// A template failure counts only as the loop wrote it (snap): one a
		// row names that was not failed before the hook is no evidence.
		if !misses && !unconsumed && !capture && len(snap.misses) == 0 && len(snap.unconsumed) == 0 && len(snap.capture) == 0 && len(snap.templates) == 0 {
			continue
		}
		// The row that carries the test's verdict, and so its evidence.
		verdictRow := rows[0]
		if failedRow >= 0 {
			verdictRow = failedRow
		} else if !allIgnored {
			for _, i := range rows {
				if results[i].Status != models.TestStatusIgnored {
					verdictRow = i
					break
				}
			}
		}
		v := &results[verdictRow]
		if !misses && len(snap.misses) > 0 {
			v.FailureInfo.UnmatchedCalls = append(slices.Clone(v.FailureInfo.UnmatchedCalls), snap.misses...)
		}
		if !unconsumed && len(snap.unconsumed) > 0 {
			v.FailureInfo.UnconsumedMocks = slices.Clone(snap.unconsumed)
		}
		if !capture && len(snap.capture) > 0 {
			v.FailureInfo.CaptureIncomplete = slices.Clone(snap.capture)
		}
		if len(snap.templates) > 0 {
			if !templates {
				v.TemplateFailures = slices.Clone(snap.templates)
			}
			// As markTemplateFailures writes it: a template failure is high
			// risk, whatever the hook made of it. The set's tally reads the
			// result's risk; JUnit the row's.
			v.FailureInfo.Risk = models.High
			v.Result.FailureInfo.Risk = models.High
		}
		if failedRow < 0 && !allIgnored {
			for _, i := range rows {
				if results[i].Status != models.TestStatusIgnored {
					results[i].Status = models.TestStatusFailed
				}
			}
			held = appendOnce(held, id)
		}
		for _, i := range rows {
			r := &results[i]
			if r.Status != models.TestStatusFailed && r.Status != models.TestStatusIgnored {
				continue
			}
			if i != verdictRow && dataPlaneMisses(r.FailureInfo.UnmatchedCalls) == 0 && len(r.FailureInfo.UnconsumedMocks) == 0 && len(r.FailureInfo.CaptureIncomplete) == 0 && len(r.TemplateFailures) == 0 {
				continue
			}
			cats := slices.Clone(r.FailureInfo.Category)
			for _, c := range snap.categories {
				cats = appendCategoryUnique(cats, c)
			}
			r.FailureInfo.Category = cats
		}
	}
	return results, held
}

// attachStreamDepResults writes a streamed test's dependency rows, under the
// proven switch: the same rows, category and unconsumed mocks a main-loop
// test gets (buildDepResults, attachDepResults), from the same inputs its
// verdict read (unconsumedTestMocks). Without the switch the streaming pass
// writes none (TestStreamingPathDoesNotWriteDepResults): its expected list was
// never filtered then, and is now, by eligibleExpectedEntries in both.
func attachStreamDepResults(result *models.TestResult, status models.TestStatus, expected []models.MockEntry, consumed []models.MockState, valid bool, excluded map[string]bool, kinds map[string]models.Kind, lookup map[string]mockDisplayInfo) {
	attachDepResults(result, status, buildDepResults(expected, consumed, valid, excluded, kinds, lookup), true)
}

// noteConsumers records that test consumed each of consumed: each mock its
// drain credits to another test's call (MockState.CreditTo) that test.
func noteConsumers(consumers map[string][]string, test string, consumed []models.MockState) {
	for _, m := range consumed {
		by := test
		if m.CreditTo != "" {
			by = m.CreditTo
		}
		if !slices.Contains(consumers[m.Name], by) {
			consumers[m.Name] = append(consumers[m.Name], by)
		}
	}
}

// markRecordedIn names, on each call of the set's results no mock answered
// that is a recording its test does not own (FailureInfo.UnmatchedCalls,
// NotOwned: the parser matched it to ClosestMock), the other test that owns
// that recording (owners: each owned mock's tests, sorted), if one does: the
// call is likely one that test recorded, such as a later exchange of a
// connection it opened at record time and this test opened at replay. A
// recording its own test owns too, or none owns (one recorded between tests),
// is named with none (models.UnmatchedCall.NameRecordedIn, which keploy mock
// replay's receipt shares). On each miss that names an earlier recording of
// its method and path (Earlier) it names that recording's owner too
// (models.UnmatchedCall.NameEarlierIn). It returns "test: call (closest mock,
// recorded in test)" for each RecordedIn it named.
func markRecordedIn(results []models.TestResult, owners map[string][]string) []string {
	var named []string
	for i := range results {
		r := &results[i]
		for j := range r.FailureInfo.UnmatchedCalls {
			c := &r.FailureInfo.UnmatchedCalls[j]
			if c.NameRecordedIn(r.TestCaseID, owners) {
				named = append(named, fmt.Sprintf("%s: %s (%s, recorded in %s)", r.TestCaseID, models.UnmatchedCallLogName(*c), c.ClosestMock, c.RecordedIn))
			}
			// As keploy mock replay's receipt does (withRecordedIn).
			c.NameEarlierIn(r.TestCaseID, owners)
		}
	}
	return named
}

// ownersOf is the tests that own each mock of the plan, by name, sorted
// (models.MockOwners).
func (p *exactPlan) ownersOf() map[string][]string {
	if p == nil {
		return nil
	}
	return models.MockOwners(p.owned)
}

// markConsumedBy names, on each unconsumed test mock of the set's results
// (FailureInfo.UnconsumedMocks), the first other test that consumed it, if
// any: the call was made, by a sibling. It returns "test: mock (by sibling)"
// for each it named.
func markConsumedBy(results []models.TestResult, consumers map[string][]string) []string {
	var pairs []string
	for i := range results {
		r := &results[i]
		for j := range r.FailureInfo.UnconsumedMocks {
			u := &r.FailureInfo.UnconsumedMocks[j]
			for _, by := range consumers[u.Name] {
				if by != r.TestCaseID {
					u.ConsumedBy = by
					pairs = append(pairs, fmt.Sprintf("%s: %s (by %s)", r.TestCaseID, u.Name, by))
					break
				}
			}
		}
	}
	return pairs
}

// streamAssertedConsumption is what a streamed test consumed that its mock-set
// comparison reads. With the proven switch off it is all of it, as before.
// Under the switch the mocks the assertion does not own are left out of the
// consumed side as they are left out of the expected side: protocol-phase
// mocks by name (excluded, the set excludedFromTestMockAssertion builds, which
// covers MySQL's session-reusable commands and registered hooks) and the
// kinds and types consumedOutsideAssertion leaves out, so an extra COM_PING
// is no diverged mock set.
func streamAssertedConsumption(consumed []models.MockState, excluded map[string]bool) []models.MockState {
	if !provenswitch.On() {
		return consumed
	}
	out := make([]models.MockState, 0, len(consumed))
	for _, m := range consumed {
		if excluded[m.Name] || consumedOutsideAssertion(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}
