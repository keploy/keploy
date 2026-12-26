package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// ColdCacheClockEqualFunc reports whether two differing scalar values move
// with the clock between askedAt and ownAt under the shared clock rule.
type ColdCacheClockEqualFunc func(fieldName, askedVal string, askedAt time.Time, ownVal string, ownAt time.Time) bool

var defaultColdCacheClockEqual atomic.Pointer[ColdCacheClockEqualFunc]

// RegisterColdCacheClockEqual installs the process-wide shared clock-value
// comparator (backed by dynamicval.MatchTimestamp) used by
// EvaluateColdCacheNoiseGuard when ColdCacheNoiseGuardInput.ClockEqual is nil.
func RegisterColdCacheClockEqual(fn ColdCacheClockEqualFunc) {
	if fn == nil {
		defaultColdCacheClockEqual.Store(nil)
		return
	}
	f := fn
	defaultColdCacheClockEqual.Store(&f)
}

// ColdCacheMockInfo describes a recording looked up by name when evaluating
// whether a cross-test cold-cache READ hit left an own recording of the same
// kind and call shape unused.
type ColdCacheMockInfo struct {
	Kind    Kind
	CallKey string
	Summary string
	Mock    *Mock
}

// ColdCacheNoiseGuardInput holds the inputs for EvaluateColdCacheNoiseGuard.
type ColdCacheNoiseGuardInput struct {
	MockStats       MockStats
	TestCaseResults []TestResult
	TestOwnedMocks  map[string][]string
	ConsumedByTest  map[string]map[string]struct{}
	ResolveMock     func(name string) (ColdCacheMockInfo, bool)
	ClockEqual      ColdCacheClockEqualFunc
}

// ColdCacheNoiseFinding records one case where a call during TestCaseID was
// answered from another test's recording while an own recording of the same
// kind and call shape stayed unused.
type ColdCacheNoiseFinding struct {
	TestCaseID    string
	Kind          Kind
	CallShape     string
	AskedMock     string
	AskedOwner    string
	UnusedOwnMock string
	AskedValue    string
	RecordedValue string
	Reason        string
}

const coldCacheBetweenTestsOwner = "<between-tests>"

// EvaluateColdCacheNoiseGuard implements the shared cold-cache noise-learning
// guard across keploy replay, enterprise auto-noise/curation, and k8s-proxy
// two-pass replay: if a call of a test was answered from another test's
// recording AND an own recording of the same kind and call shape stayed
// unused, that round must learn no noise from the test and keep it failed with
// a reason naming both the asked and recorded values
// ("asked for <asked>, recorded was <recorded>").
//
// When MockStats.ColdCacheCrossTest is empty (normal sets), this returns nil
// immediately without resolving any recordings.
func EvaluateColdCacheNoiseGuard(in ColdCacheNoiseGuardInput) map[string][]ColdCacheNoiseFinding {
	if len(in.MockStats.ColdCacheCrossTest) == 0 {
		return nil
	}
	hitsByTest := make(map[string][]ColdCacheNotice)
	for _, hit := range in.MockStats.ColdCacheCrossTest {
		if hit.ServingTest == "" || hit.OwnerTest == "" || hit.OwnerTest == coldCacheBetweenTestsOwner || hit.OwnerTest == hit.ServingTest {
			continue
		}
		hitsByTest[hit.ServingTest] = append(hitsByTest[hit.ServingTest], hit)
	}
	if len(hitsByTest) == 0 {
		return nil
	}

	// Build per-test consumed mock sets from explicit ConsumedByTest plus any
	// TestResult evidence (ActualMocks / MatchedCalls).
	consumedByTest := make(map[string]map[string]struct{}, len(hitsByTest))
	addConsumed := func(tcID, name string) {
		if tcID == "" || name == "" {
			return
		}
		s := consumedByTest[tcID]
		if s == nil {
			s = make(map[string]struct{})
			consumedByTest[tcID] = s
		}
		s[name] = struct{}{}
	}
	for tcID, names := range in.ConsumedByTest {
		for name := range names {
			addConsumed(tcID, name)
		}
	}
	for _, tr := range in.TestCaseResults {
		if _, hasHits := hitsByTest[tr.TestCaseID]; !hasHits {
			continue
		}
		if tr.MockMismatches != nil {
			for _, m := range tr.MockMismatches.ActualMocks {
				addConsumed(tr.TestCaseID, m.Name)
			}
		}
		if tr.FailureInfo.MockMismatch != nil {
			for _, m := range tr.FailureInfo.MockMismatch.ActualMocks {
				addConsumed(tr.TestCaseID, m.Name)
			}
		}
	}

	// Track own mocks served cold to another test alongside the serving-order
	// index in ColdCacheCrossTest, plus each test's earliest cross-test hit
	// index. Excusing an own recording ONLY when a borrower used it strictly
	// BEFORE the owning test's first cold hit (borrowIdx < firstHitIdx[owner])
	// and that borrower is clean (memoized, strictly O(N) because indices
	// strictly decrease) keeps Run B TTL warm->cold cascades green while
	// catching swaps, 3-test rotations, off-by-one shifts, AND later clean
	// borrowers triggered by an earlier test's bug.
	type coldBorrow struct {
		servingTest string
		idx         int
	}
	coldServedByOther := make(map[string][]coldBorrow, len(in.MockStats.ColdCacheCrossTest))
	firstHitIdx := make(map[string]int, len(hitsByTest))
	for idx, hit := range in.MockStats.ColdCacheCrossTest {
		if hit.MockName == "" || hit.ServingTest == "" || hit.OwnerTest == "" || hit.OwnerTest == "<between-tests>" || hit.ServingTest == hit.OwnerTest {
			continue
		}
		if _, seen := firstHitIdx[hit.ServingTest]; !seen {
			firstHitIdx[hit.ServingTest] = idx
		}
		coldServedByOther[hit.MockName] = append(coldServedByOther[hit.MockName], coldBorrow{
			servingTest: hit.ServingTest,
			idx:         idx,
		})
	}

	resolve := in.ResolveMock
	if resolve == nil {
		resolve = func(string) (ColdCacheMockInfo, bool) { return ColdCacheMockInfo{}, false }
	}
	clockEqual := in.ClockEqual
	if clockEqual == nil {
		if fn := defaultColdCacheClockEqual.Load(); fn != nil {
			clockEqual = *fn
		}
	}

	unusedOwnCache := make(map[string][]string, len(in.TestOwnedMocks))
	getUnusedOwn := func(testID string) []string {
		if cached, ok := unusedOwnCache[testID]; ok {
			return cached
		}
		ownRaw := in.TestOwnedMocks[testID]
		if len(ownRaw) == 0 {
			unusedOwnCache[testID] = nil
			return nil
		}
		consumed := consumedByTest[testID]
		seenOwn := make(map[string]struct{}, len(ownRaw))
		var list []string
		for _, name := range ownRaw {
			if name == "" {
				continue
			}
			if _, dup := seenOwn[name]; dup {
				continue
			}
			seenOwn[name] = struct{}{}
			if _, used := consumed[name]; used {
				continue
			}
			list = append(list, name)
		}
		unusedOwnCache[testID] = list
		return list
	}

	var isBorrowerClean func(borrower string, kind Kind, callKey, hitShape string, refMock *Mock, memo map[string]bool, visiting map[string]bool) bool
	isBorrowerClean = func(borrower string, kind Kind, callKey, hitShape string, refMock *Mock, memo map[string]bool, visiting map[string]bool) bool {
		if res, ok := memo[borrower]; ok {
			return res
		}
		if visiting[borrower] {
			return false
		}
		visiting[borrower] = true
		defer delete(visiting, borrower)
		borrowerFirst, hasFirst := firstHitIdx[borrower]
		for _, u := range getUnusedOwn(borrower) {
			uInfo, ok := resolve(u)
			if !ok {
				continue
			}
			if uInfo.Mock != nil && (uInfo.Mock.Kind == DNS || uInfo.Mock.Kind == ConnectionFailure || uInfo.Mock.IsUndelivered()) {
				continue
			}
			uKind := uInfo.Kind
			if uKind == "" && uInfo.Mock != nil {
				uKind = uInfo.Mock.Kind
			}
			if !sameColdCacheKind(kind, uKind) {
				continue
			}
			uKey := strings.TrimSpace(uInfo.CallKey)
			if uKey == "" && uInfo.Mock != nil {
				uKey = strings.TrimSpace(MockCallKey(uInfo.Mock))
			}
			if !sameColdCacheCallShapeMocks(callKey, uKey, hitShape, uInfo.Summary, refMock, uInfo.Mock) {
				continue
			}
			excused := false
			for _, nb := range coldServedByOther[u] {
				if nb.servingTest == borrower {
					continue
				}
				if hasFirst && nb.idx >= borrowerFirst {
					continue
				}
				if isBorrowerClean(nb.servingTest, kind, callKey, hitShape, refMock, memo, visiting) {
					excused = true
					break
				}
			}
			if !excused {
				memo[borrower] = false
				return false
			}
		}
		memo[borrower] = true
		return true
	}

	var out map[string][]ColdCacheNoiseFinding
	for tcID, hits := range hitsByTest {
		unusedOwn := getUnusedOwn(tcID)
		if len(unusedOwn) == 0 {
			continue
		}

		type findingKey struct {
			asked string
			own   string
		}
		seenFindings := make(map[findingKey]struct{})

		for _, hit := range hits {
			askedInfo, _ := resolve(hit.MockName)
			askedKind := askedInfo.Kind
			if askedKind == "" && askedInfo.Mock != nil {
				askedKind = askedInfo.Mock.Kind
			}
			if askedKind == "" {
				askedKind = hit.Kind
			}
			askedKey := strings.TrimSpace(askedInfo.CallKey)
			if askedKey == "" && askedInfo.Mock != nil {
				askedKey = strings.TrimSpace(MockCallKey(askedInfo.Mock))
			}

			for _, ownName := range unusedOwn {
				if ownName == hit.MockName {
					continue
				}
				if usedBy := coldServedByOther[ownName]; len(usedBy) > 0 {
					ownerFirst, hasOwnerFirst := firstHitIdx[tcID]
					memo := make(map[string]bool)
					visiting := map[string]bool{tcID: true}
					excused := false
					for _, b := range usedBy {
						if b.servingTest == tcID {
							continue
						}
						if hasOwnerFirst && b.idx >= ownerFirst {
							continue
						}
						if isBorrowerClean(b.servingTest, askedKind, askedKey, hit.CallShape, askedInfo.Mock, memo, visiting) {
							excused = true
							break
						}
					}
					if excused {
						continue
					}
				}
				ownInfo, ok := resolve(ownName)
				if !ok {
					continue
				}
				if ownInfo.Mock != nil && (ownInfo.Mock.Kind == DNS || ownInfo.Mock.Kind == ConnectionFailure || ownInfo.Mock.IsUndelivered()) {
					continue
				}
				ownKind := ownInfo.Kind
				if ownKind == "" && ownInfo.Mock != nil {
					ownKind = ownInfo.Mock.Kind
				}
				if !sameColdCacheKind(askedKind, ownKind) {
					continue
				}
				ownKey := strings.TrimSpace(ownInfo.CallKey)
				if ownKey == "" && ownInfo.Mock != nil {
					ownKey = strings.TrimSpace(MockCallKey(ownInfo.Mock))
				}
				if !sameColdCacheCallShapeMocks(askedKey, ownKey, hit.CallShape, ownInfo.Summary, askedInfo.Mock, ownInfo.Mock) {
					continue
				}
				fk := findingKey{asked: hit.MockName, own: ownName}
				if _, dup := seenFindings[fk]; dup {
					continue
				}

				askedVal, recordedVal := MockRequestDiffLabels(askedInfo.Mock, ownInfo.Mock)
				if askedInfo.Mock != nil && ownInfo.Mock != nil && coldCacheRequestsEqual(askedInfo.Mock, ownInfo.Mock) {
					continue
				}
				if askedInfo.Mock != nil && ownInfo.Mock != nil && coldCacheAnswersEqual(askedInfo.Mock, ownInfo.Mock, clockEqual) {
					continue
				}
				seenFindings[fk] = struct{}{}
				if askedVal == "" {
					askedVal = firstNonEmpty(strings.TrimSpace(askedInfo.Summary), strings.TrimSpace(hit.CallShape), hit.MockName)
				}
				if recordedVal == "" {
					recordedVal = firstNonEmpty(strings.TrimSpace(ownInfo.Summary), ownName)
				}
				if askedVal == recordedVal && hit.MockName != "" && ownName != "" && hit.MockName != ownName {
					askedVal = fmt.Sprintf("%s (%s)", askedVal, hit.MockName)
					recordedVal = fmt.Sprintf("%s (%s)", recordedVal, ownName)
				}
				reason := fmt.Sprintf(
					"asked for %s, recorded was %s (answered from %s recording %s while own recording %s stayed unused)",
					askedVal, recordedVal, hit.OwnerTest, hit.MockName, ownName,
				)
				if out == nil {
					out = make(map[string][]ColdCacheNoiseFinding)
				}
				out[tcID] = append(out[tcID], ColdCacheNoiseFinding{
					TestCaseID:    tcID,
					Kind:          askedKind,
					CallShape:     firstNonEmpty(hit.CallShape, askedKey),
					AskedMock:     hit.MockName,
					AskedOwner:    hit.OwnerTest,
					UnusedOwnMock: ownName,
					AskedValue:    askedVal,
					RecordedValue: recordedVal,
					Reason:        reason,
				})
				// Keep at most one finding per cross-test hit so large sets
				// with many unused recordings stay O(hits), not O(hits*unused).
				break
			}
		}
	}
	return out
}

// ColdCacheNoiseBlocked returns every AnswerColdCacheOtherTest entry recorded
// on tr.Answers. Downstream noise learners (enterprise CLI auto-noise,
// replayengine curation, k8s-proxy two-pass hooks) call this to refuse noise
// learning and keep the test failed.
func ColdCacheNoiseBlocked(tr TestResult) []UnmatchedCall {
	var out []UnmatchedCall
	for _, a := range tr.Answers {
		if a.Answer == AnswerColdCacheOtherTest {
			out = append(out, a)
		}
	}
	return out
}

// ColdCacheNoiseBlockedLines formats console summary lines for tests whose
// noise learning was blocked due to cross-test cold-cache substitution.
func ColdCacheNoiseBlockedLines(testCaseID string, answers []UnmatchedCall) []string {
	var lines []string
	for _, a := range answers {
		if a.Answer != AnswerColdCacheOtherTest {
			continue
		}
		detail := strings.TrimSpace(a.Diff)
		if detail == "" {
			detail = strings.TrimSpace(a.ActualSummary)
		}
		lines = append(lines, fmt.Sprintf("  %s: noise learning skipped (another test's recording answered while own %s stayed unused): %s",
			testCaseID, a.ClosestMock, detail))
	}
	return lines
}

func sameColdCacheKind(a, b Kind) bool {
	if a == b {
		return a != ""
	}
	norm := func(k Kind) Kind {
		switch k {
		case Postgres, PostgresV2, PostgresV3:
			return PostgresV3
		default:
			return k
		}
	}
	return norm(a) == norm(b) && norm(a) != ""
}

func sameColdCacheCallShapeMocks(askedKey, ownKey, hitShape, ownSummary string, askedMock, ownMock *Mock) bool {
	if sameColdCacheCallShape(askedKey, ownKey, hitShape, ownSummary) {
		return true
	}
	// Real Postgres v3 recordings always populate SQLAstHash, so MockCallKey
	// returns "postgres|ast:<hash>" and schema/table changes produce distinct
	// hashes. Fall back to SQLNormalized with the single-table rule so tenant
	// schema/table swaps (alice.orders -> bob.orders) are still caught.
	if strings.HasPrefix(askedKey, "postgres|ast:") && strings.HasPrefix(ownKey, "postgres|ast:") && askedMock != nil && ownMock != nil {
		aq := pgV3QueryFromMock(askedMock)
		oq := pgV3QueryFromMock(ownMock)
		if aq != nil && oq != nil && strings.TrimSpace(aq.SQLNormalized) != "" && strings.TrimSpace(oq.SQLNormalized) != "" {
			return sameSQLCallKeySingleTableDiff("postgres|"+strings.ToLower(strings.TrimSpace(aq.SQLNormalized)), "postgres|"+strings.ToLower(strings.TrimSpace(oq.SQLNormalized)))
		}
	}
	return false
}

func coldCacheRequestsEqual(asked, own *Mock) bool {
	if asked == nil || own == nil {
		return false
	}
	if asked.Spec.HTTPReq != nil && own.Spec.HTTPReq != nil {
		if asked.Spec.HTTPReq.BodyRef != (BodyRef{}) || own.Spec.HTTPReq.BodyRef != (BodyRef{}) ||
			asked.Spec.HTTPReq.BodyUndecoded || own.Spec.HTTPReq.BodyUndecoded ||
			asked.Spec.HTTPReq.Binary != "" || own.Spec.HTTPReq.Binary != "" {
			return false
		}
		if !strings.EqualFold(string(asked.Spec.HTTPReq.Method), string(own.Spec.HTTPReq.Method)) ||
			asked.Spec.HTTPReq.URL != own.Spec.HTTPReq.URL ||
			asked.Spec.HTTPReq.Body != own.Spec.HTTPReq.Body ||
			!bytes.Equal(asked.Spec.HTTPReq.BodyRaw, own.Spec.HTTPReq.BodyRaw) {
			return false
		}
		return equalColdCacheHTTPHeaders(asked.Spec.HTTPReq.Header, own.Spec.HTTPReq.Header)
	}
	if aq, oq := pgV3QueryFromMock(asked), pgV3QueryFromMock(own); aq != nil && oq != nil {
		if aq.SQLNormalized != oq.SQLNormalized {
			return false
		}
		return rawPostgresV3CellsEqual(aq.BindValues, oq.BindValues) && rawPostgresV3CellsEqual(aq.Literals, oq.Literals)
	}
	if len(asked.Spec.MySQLRequests) > 0 && len(own.Spec.MySQLRequests) > 0 {
		aq, oq := mysqlSQLIdentity(asked), mysqlSQLIdentity(own)
		if aq == "" || oq == "" || aq != oq {
			return false
		}
		ap, aHasP := mysqlRawParams(asked)
		op, oHasP := mysqlRawParams(own)
		if aHasP != oHasP {
			return false
		}
		return rawMySQLParamsEqual(ap, op)
	}
	return false
}

// mysqlSQLIdentity returns the SQL text identifying a MySQL QueryPacket or
// StmtExecutePacket (from packet SQL or recorded query metadata), or "" when
// SQL identity cannot be verified (fail-closed).
func mysqlSQLIdentity(m *Mock) string {
	if q := mysqlQueryText(m); q != "" {
		return q
	}
	if m == nil {
		return ""
	}
	for _, req := range m.Spec.MySQLRequests {
		switch req.PacketBundle.Message.(type) {
		case *mysql.StmtExecutePacket, mysql.StmtExecutePacket:
			if q := strings.TrimSpace(mysqlMetaSQL(req.Meta, m.Spec.Metadata)); q != "" {
				return q
			}
		}
	}
	return ""
}

func rawPostgresV3CellsEqual(a, b PostgresV3Cells) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !rawColdCacheValueEqual(a[i].Value, b[i].Value) {
			return false
		}
	}
	return true
}

func mysqlRawParams(m *Mock) ([]mysql.Parameter, bool) {
	if m == nil {
		return nil, false
	}
	for _, req := range m.Spec.MySQLRequests {
		switch pkt := req.PacketBundle.Message.(type) {
		case *mysql.StmtExecutePacket:
			if pkt != nil {
				return pkt.Parameters, true
			}
		case mysql.StmtExecutePacket:
			return pkt.Parameters, true
		case *mysql.QueryPacket:
			if pkt != nil && len(pkt.Parameters) > 0 {
				return pkt.Parameters, true
			}
		case mysql.QueryPacket:
			if len(pkt.Parameters) > 0 {
				return pkt.Parameters, true
			}
		}
	}
	return nil, false
}

func rawMySQLParamsEqual(a, b []mysql.Parameter) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Type != b[i].Type || a[i].Name != b[i].Name || a[i].Unsigned != b[i].Unsigned {
			return false
		}
		if !rawColdCacheValueEqual(a[i].Value, b[i].Value) {
			return false
		}
	}
	return true
}

// rawColdCacheValueEqual compares two request parameter/cell values strictly
// by Go type and raw bytes without display formatting or truncation.
func rawColdCacheValueEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	switch av := a.(type) {
	case []byte:
		return bytes.Equal(av, b.([]byte))
	case PostgresV3CellRaw:
		bv := b.(PostgresV3CellRaw)
		return av.Format == bv.Format && bytes.Equal(av.Bytes, bv.Bytes)
	case *PostgresV3CellRaw:
		bv := b.(*PostgresV3CellRaw)
		if av == nil || bv == nil {
			return av == bv
		}
		return av.Format == bv.Format && bytes.Equal(av.Bytes, bv.Bytes)
	case time.Time:
		return av.Equal(b.(time.Time))
	default:
		return reflect.DeepEqual(a, b)
	}
}

func equalColdCacheHTTPHeaders(a, b map[string]string) bool {
	norm := func(h map[string]string) map[string]string {
		out := make(map[string]string, len(h))
		for k, v := range h {
			lk := strings.ToLower(strings.TrimSpace(k))
			switch lk {
			case "", "date", "user-agent", "content-length", "x-request-id", "x-correlation-id", "x-trace-id", "traceparent", "tracestate":
				continue
			}
			out[lk] = strings.TrimSpace(v)
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, v := range na {
		if nb[k] != v {
			return false
		}
	}
	return true
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameColdCacheCallShape(askedKey, ownKey, hitShape, ownSummary string) bool {
	if askedKey != "" && ownKey != "" {
		if askedKey == ownKey {
			return true
		}
		// Redis call keys include the literal key ("redis|GET slot:alice:db").
		// Two calls with the same Redis command (e.g. GET vs GET) share the
		// same call shape even when they ask for different keys.
		if aCmd, ok := redisCallKeyCommand(askedKey); ok {
			if oCmd, ok2 := redisCallKeyCommand(ownKey); ok2 {
				return aCmd == oCmd
			}
		}
		// HTTP/HTTP2 call keys preserve single-case words in path segments
		// ("http|pricing|GET /rates/USD" vs "http|pricing|GET /rates/EUR", or
		// "/customers/alice/orders" vs "/customers/bob/orders"). Treat two
		// keys with the same scheme, host, method, and operation whose path
		// differs in exactly one segment as the same call shape.
		if sameHTTPCallKeyOnePathSegmentDiff(askedKey, ownKey) {
			return true
		}
		// MongoDB call keys ("mongo|find on app.orders_alice" vs
		// "mongo|find on app.orders_bob"): same command with a tenant-scoped
		// collection/db change.
		if sameMongoCallKeyTenantDiff(askedKey, ownKey) {
			return true
		}
		// Postgres/MySQL call keys ("postgres|select ... from alice.orders ..."
		// vs "postgres|select ... from bob.orders ..."): same SQL shape with
		// a single differing schema/table identifier token.
		if sameSQLCallKeySingleTableDiff(askedKey, ownKey) {
			return true
		}
		return false
	}
	hs := strings.TrimSpace(hitShape)
	if hs == "" {
		return false
	}
	if ownKey != "" && strings.EqualFold(hs, ownKey) {
		return true
	}
	if os := strings.TrimSpace(ownSummary); os != "" && strings.EqualFold(hs, os) {
		return true
	}
	return false
}

func sameHTTPCallKeyOnePathSegmentDiff(aKey, oKey string) bool {
	as, ah, am, ap, ao, aok := parseHTTPCallKeyParts(aKey)
	os, oh, om, op, oop, ook := parseHTTPCallKeyParts(oKey)
	if !aok || !ook || as != os || ah != oh || am != om || ao != oop {
		return false
	}
	aSegs := splitNonEmpty(ap, "/")
	oSegs := splitNonEmpty(op, "/")
	if len(aSegs) < 2 || len(aSegs) != len(oSegs) {
		return false
	}
	diffs := 0
	for i := range aSegs {
		if aSegs[i] != oSegs[i] {
			diffs++
			if diffs > 1 {
				return false
			}
		}
	}
	return diffs == 1
}

func parseHTTPCallKeyParts(key string) (scheme, host, method, path, op string, ok bool) {
	parts := strings.Split(key, "|")
	if len(parts) < 2 {
		return "", "", "", "", "", false
	}
	scheme = parts[0]
	if scheme != "http" && scheme != "http2" {
		return "", "", "", "", "", false
	}
	mpIdx := -1
	for i := 1; i < len(parts); i++ {
		if strings.Contains(parts[i], " ") {
			mpIdx = i
			break
		}
	}
	if mpIdx < 0 {
		return "", "", "", "", "", false
	}
	sp := strings.IndexByte(parts[mpIdx], ' ')
	method = parts[mpIdx][:sp]
	path = strings.TrimSpace(parts[mpIdx][sp+1:])
	if method == "" || path == "" {
		return "", "", "", "", "", false
	}
	if mpIdx > 1 {
		host = strings.Join(parts[1:mpIdx], "|")
	}
	if mpIdx+1 < len(parts) {
		op = strings.Join(parts[mpIdx+1:], "|")
	}
	return scheme, host, method, path, op, true
}

func sameMongoCallKeyTenantDiff(aKey, oKey string) bool {
	if !strings.HasPrefix(aKey, "mongo|") || !strings.HasPrefix(oKey, "mongo|") {
		return false
	}
	aRest := strings.TrimPrefix(aKey, "mongo|")
	oRest := strings.TrimPrefix(oKey, "mongo|")
	aIdx := strings.Index(aRest, " on ")
	oIdx := strings.Index(oRest, " on ")
	if aIdx <= 0 || oIdx <= 0 {
		return false
	}
	if aRest[:aIdx] != oRest[:oIdx] {
		return false
	}
	aTarget := strings.TrimSpace(aRest[aIdx+4:])
	oTarget := strings.TrimSpace(oRest[oIdx+4:])
	if aTarget == "" || oTarget == "" || aTarget == oTarget {
		return false
	}
	aDB, aColl, aHasDot := strings.Cut(aTarget, ".")
	oDB, oColl, oHasDot := strings.Cut(oTarget, ".")
	if aHasDot && oHasDot {
		return aDB == oDB || aColl == oColl
	}
	return !aHasDot && !oHasDot
}

func sameSQLCallKeySingleTableDiff(aKey, oKey string) bool {
	var prefix string
	switch {
	case strings.HasPrefix(aKey, "postgres|") && strings.HasPrefix(oKey, "postgres|"):
		prefix = "postgres|"
	case strings.HasPrefix(aKey, "mysql|") && strings.HasPrefix(oKey, "mysql|"):
		prefix = "mysql|"
	default:
		return false
	}
	aToks := strings.Fields(strings.TrimPrefix(aKey, prefix))
	oToks := strings.Fields(strings.TrimPrefix(oKey, prefix))
	if len(aToks) < 3 || len(aToks) != len(oToks) {
		return false
	}
	diffIdx := -1
	for i := range aToks {
		if aToks[i] != oToks[i] {
			if diffIdx >= 0 {
				return false
			}
			diffIdx = i
		}
	}
	if diffIdx <= 0 {
		return false
	}
	prev := strings.ToLower(aToks[diffIdx-1])
	if prev != "from" && prev != "join" && prev != "into" && prev != "update" {
		return false
	}
	// Require a schema-qualified name sharing table/schema or a shared
	// underscore/hyphen prefix so completely unrelated tables stay distinct.
	aT, oT := aToks[diffIdx], oToks[diffIdx]
	if aSch, aTbl, aDot := strings.Cut(aT, "."); aDot {
		if oSch, oTbl, oDot := strings.Cut(oT, "."); oDot {
			return aSch == oSch || aTbl == oTbl
		}
	}
	return sharedTokenPrefix(aT, oT)
}

func sharedTokenPrefix(a, b string) bool {
	for _, sep := range []string{"_", "-"} {
		aPre, _, aHas := strings.Cut(a, sep)
		oPre, _, oHas := strings.Cut(b, sep)
		if aHas && oHas && aPre != "" && aPre == oPre {
			return true
		}
	}
	return false
}

func redisCallKeyCommand(callKey string) (string, bool) {
	if !strings.HasPrefix(callKey, "redis|") {
		return "", false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(callKey, "redis|"))
	if rest == "" {
		return "", false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", false
	}
	return strings.ToUpper(fields[0]), true
}

// MockRequestDiffLabels extracts concise, human-readable labels describing the
// values asked in asked vs recorded in recorded (for example "alice/cache" and
// "alice/db" for SQL bind parameters, MongoDB filters, Redis arguments, or
// HTTP query/path/body values).
func MockRequestDiffLabels(asked, recorded *Mock) (string, string) {
	if asked == nil || recorded == nil {
		return "", ""
	}
	if a, r := pgV3RequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	if a, r := pgV2RequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	if a, r := mysqlRequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	if a, r := mongoRequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	if a, r := redisRequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	if a, r := httpRequestValueLabels(asked, recorded); a != "" && r != "" {
		return a, r
	}
	return "", ""
}

func pgV2RequestValueLabels(asked, recorded *Mock) (string, string) {
	if len(asked.Spec.PostgresRequestsV2) == 0 || len(recorded.Spec.PostgresRequestsV2) == 0 {
		return "", ""
	}
	aq := pgV2QueryText(asked)
	rq := pgV2QueryText(recorded)
	if aq != "" && rq != "" && aq != rq {
		return extractQuotedLiteralPair(aq, rq)
	}
	return "", ""
}

func pgV2QueryText(m *Mock) string {
	for _, req := range m.Spec.PostgresRequestsV2 {
		for _, pkt := range req.Packets {
			if q := extractPostgresPacketSQL(pkt.Message, pkt.Meta); q != "" {
				return q
			}
		}
	}
	return ""
}

func pgV3RequestValueLabels(asked, recorded *Mock) (string, string) {
	aq := pgV3QueryFromMock(asked)
	rq := pgV3QueryFromMock(recorded)
	if aq == nil || rq == nil {
		return "", ""
	}
	av := pgV3CellStrings(aq.BindValues)
	rv := pgV3CellStrings(rq.BindValues)
	if a, r := formatValueSlicePair(av, rv); a != "" && r != "" {
		return a, r
	}
	al := pgV3CellStrings(aq.Literals)
	rl := pgV3CellStrings(rq.Literals)
	if a, r := formatValueSlicePair(al, rl); a != "" && r != "" {
		return a, r
	}
	if aq.SQLNormalized != "" && rq.SQLNormalized != "" && aq.SQLNormalized != rq.SQLNormalized {
		if a, r := singleDifferingSQLToken(aq.SQLNormalized, rq.SQLNormalized); a != "" && r != "" {
			return a, r
		}
	}
	return "", ""
}

func singleDifferingSQLToken(aSQL, rSQL string) (string, string) {
	at := strings.Fields(aSQL)
	rt := strings.Fields(rSQL)
	if len(at) == 0 || len(at) != len(rt) {
		return "", ""
	}
	idx := -1
	for i := range at {
		if at[i] != rt[i] {
			if idx >= 0 {
				return "", ""
			}
			idx = i
		}
	}
	if idx < 0 {
		return "", ""
	}
	return sanitizeDiffText(at[idx]), sanitizeDiffText(rt[idx])
}

func pgV3QueryFromMock(m *Mock) *PostgresV3QuerySpec {
	if m == nil || m.Spec.PostgresV3 == nil {
		return nil
	}
	return m.Spec.PostgresV3.Query
}

func pgV3CellStrings(cells PostgresV3Cells) []string {
	if len(cells) == 0 {
		return nil
	}
	out := make([]string, 0, len(cells))
	for _, c := range cells {
		out = append(out, formatCompactScalar(c.Value))
	}
	return out
}

func mysqlRequestValueLabels(asked, recorded *Mock) (string, string) {
	if len(asked.Spec.MySQLRequests) == 0 || len(recorded.Spec.MySQLRequests) == 0 {
		return "", ""
	}
	av := mysqlParamStrings(asked)
	rv := mysqlParamStrings(recorded)
	if a, r := formatValueSlicePair(av, rv); a != "" && r != "" {
		return a, r
	}
	aq := mysqlQueryText(asked)
	rq := mysqlQueryText(recorded)
	if aq != "" && rq != "" && aq != rq {
		return extractQuotedLiteralPair(aq, rq)
	}
	return "", ""
}

func mysqlParamStrings(m *Mock) []string {
	for _, req := range m.Spec.MySQLRequests {
		switch pkt := req.PacketBundle.Message.(type) {
		case *mysql.StmtExecutePacket:
			if pkt != nil && len(pkt.Parameters) > 0 {
				out := make([]string, 0, len(pkt.Parameters))
				for _, p := range pkt.Parameters {
					out = append(out, formatCompactScalar(p.Value))
				}
				return out
			}
		case mysql.StmtExecutePacket:
			if len(pkt.Parameters) > 0 {
				out := make([]string, 0, len(pkt.Parameters))
				for _, p := range pkt.Parameters {
					out = append(out, formatCompactScalar(p.Value))
				}
				return out
			}
		case *mysql.QueryPacket:
			if pkt != nil && len(pkt.Parameters) > 0 {
				out := make([]string, 0, len(pkt.Parameters))
				for _, p := range pkt.Parameters {
					out = append(out, formatCompactScalar(p.Value))
				}
				return out
			}
		case mysql.QueryPacket:
			if len(pkt.Parameters) > 0 {
				out := make([]string, 0, len(pkt.Parameters))
				for _, p := range pkt.Parameters {
					out = append(out, formatCompactScalar(p.Value))
				}
				return out
			}
		}
	}
	return nil
}

func mysqlQueryText(m *Mock) string {
	for _, req := range m.Spec.MySQLRequests {
		switch pkt := req.PacketBundle.Message.(type) {
		case *mysql.QueryPacket:
			if pkt != nil {
				if q := strings.TrimSpace(firstNonEmpty(pkt.Query, pkt.LegacyQuery)); q != "" {
					return q
				}
			}
		case mysql.QueryPacket:
			if q := strings.TrimSpace(firstNonEmpty(pkt.Query, pkt.LegacyQuery)); q != "" {
				return q
			}
		}
	}
	return ""
}

func mongoRequestValueLabels(asked, recorded *Mock) (string, string) {
	if len(asked.Spec.MongoRequests) == 0 || len(recorded.Spec.MongoRequests) == 0 {
		return "", ""
	}
	ad := mongoRequestDocMap(asked)
	rd := mongoRequestDocMap(recorded)
	if len(ad) > 0 && len(rd) > 0 {
		// Prefer filter / query subdocuments when present so boilerplate fields
		// ($db, find, lsid, $clusterTime) do not crowd out the query values.
		af := mongoFocusSubdoc(ad)
		rf := mongoFocusSubdoc(rd)
		if a, r := diffJSONObjectLabels(af, rf); a != "" && r != "" {
			return a, r
		}
		if a, r := diffJSONObjectLabels(ad, rd); a != "" && r != "" {
			return a, r
		}
	}
	// If filters matched (e.g., tenant-scoped collection or database name
	// differed), surface the differing command target collection/db.
	_, aTarget := mongoCommandAndCollectionFromRequest(&asked.Spec.MongoRequests[0])
	_, rTarget := mongoCommandAndCollectionFromRequest(&recorded.Spec.MongoRequests[0])
	if aTarget != "" && rTarget != "" && aTarget != rTarget {
		return sanitizeDiffText(aTarget), sanitizeDiffText(rTarget)
	}
	as := mongoRawRequestDoc(asked)
	rs := mongoRawRequestDoc(recorded)
	if as != "" && rs != "" && as != rs && !looksSensitiveRawText(as) && !looksSensitiveRawText(rs) {
		return truncateLabel(as, 96), truncateLabel(rs, 96)
	}
	return "", ""
}

func mongoRequestDocMap(m *Mock) map[string]any {
	raw := mongoRawRequestDoc(m)
	if raw == "" || len(raw) > maxDiffJSONBodyBytes {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil
	}
	return doc
}

func mongoRawRequestDoc(m *Mock) string {
	for _, req := range m.Spec.MongoRequests {
		switch msg := req.Message.(type) {
		case *MongoOpMessage:
			if msg != nil {
				if raw := mongoOpMsgPrimaryDoc(msg.Sections); raw != "" {
					return raw
				}
			}
		case MongoOpMessage:
			if raw := mongoOpMsgPrimaryDoc(msg.Sections); raw != "" {
				return raw
			}
		case *MongoOpQuery:
			if msg != nil && strings.TrimSpace(msg.Query) != "" {
				return strings.TrimSpace(msg.Query)
			}
		case MongoOpQuery:
			if strings.TrimSpace(msg.Query) != "" {
				return strings.TrimSpace(msg.Query)
			}
		}
	}
	return ""
}

func mongoOpMsgPrimaryDoc(sections []string) string {
	for _, sec := range sections {
		trimmed := strings.TrimSpace(sec)
		if trimmed == "" || strings.HasPrefix(trimmed, mongoSectionIdentifierPrefix) {
			continue
		}
		if rawDoc, ok := extractMongoOpMsgSingleJSON(trimmed); ok && rawDoc != "" {
			return rawDoc
		}
		return trimmed
	}
	return ""
}

func mongoFocusSubdoc(doc map[string]any) map[string]any {
	for _, key := range []string{"filter", "query"} {
		if sub, ok := doc[key].(map[string]any); ok && len(sub) > 0 {
			return sub
		}
	}
	cleaned := make(map[string]any, len(doc))
	for k, v := range doc {
		if strings.HasPrefix(k, "$") || k == "lsid" || k == "find" || k == "aggregate" || k == "count" || k == "distinct" {
			continue
		}
		cleaned[k] = v
	}
	if len(cleaned) > 0 {
		return cleaned
	}
	return doc
}

func redisRequestValueLabels(asked, recorded *Mock) (string, string) {
	if asked.Kind != REDIS && recorded.Kind != REDIS {
		return "", ""
	}
	aa := redisFullCommandArgs(asked)
	ra := redisFullCommandArgs(recorded)
	if len(aa) > 0 && isSensitiveRedisCommand(aa[0]) {
		return "", ""
	}
	if len(ra) > 0 && isSensitiveRedisCommand(ra[0]) {
		return "", ""
	}
	if len(aa) >= 2 && len(ra) >= 2 {
		if a, r := formatValueSlicePair(sanitizeSlice(aa[1:]), sanitizeSlice(ra[1:])); a != "" && r != "" {
			return a, r
		}
	}
	if len(aa) > 0 && len(ra) > 0 {
		if a, r := formatValueSlicePair(sanitizeSlice(aa), sanitizeSlice(ra)); a != "" && r != "" {
			return a, r
		}
	}
	return "", ""
}

func isSensitiveRedisCommand(cmd string) bool {
	switch strings.ToUpper(strings.TrimSpace(cmd)) {
	case "AUTH", "HELLO", "ACL":
		return true
	default:
		return false
	}
}

func redisFullCommandArgs(m *Mock) []string {
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			raw := decodeOutputBinaryBytes(msg)
			if len(raw) == 0 {
				continue
			}
			s := string(raw)
			if strings.HasPrefix(s, "*") {
				if cmds := parseRESPCommands(s); len(cmds) > 0 && len(cmds[0]) > 0 {
					return cmds[0]
				}
			}
			if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
				s = s[:nl]
			}
			fields := strings.Fields(s)
			if len(fields) > 0 && isValidInlineRedisCmd(fields[0]) {
				return fields
			}
		}
	}
	if m.Spec.Metadata != nil {
		cmd := strings.ToUpper(strings.TrimSpace(firstNonEmpty(m.Spec.Metadata["command"], m.Spec.Metadata["cmd"])))
		key := strings.TrimSpace(m.Spec.Metadata["key"])
		if cmd != "" && key != "" {
			return []string{cmd, key}
		}
	}
	return nil
}

func extractQuotedLiteralPair(aq, rq string) (string, string) {
	al := extractSingleQuotedLiterals(aq)
	rl := extractSingleQuotedLiterals(rq)
	if a, r := formatValueSlicePair(al, rl); a != "" && r != "" {
		return a, r
	}
	return truncateLabel(aq, 96), truncateLabel(rq, 96)
}

func extractSingleQuotedLiterals(sql string) []string {
	var out []string
	for i := 0; i < len(sql); i++ {
		if sql[i] != '\'' {
			continue
		}
		var b strings.Builder
		j := i + 1
		for j < len(sql) {
			if sql[j] == '\'' {
				if j+1 < len(sql) && sql[j+1] == '\'' {
					b.WriteByte('\'')
					j += 2
					continue
				}
				break
			}
			b.WriteByte(sql[j])
			j++
		}
		if j < len(sql) {
			out = append(out, b.String())
			i = j
		}
	}
	return out
}

func httpRequestValueLabels(asked, recorded *Mock) (string, string) {
	if asked.Spec.HTTPReq == nil || recorded.Spec.HTTPReq == nil {
		return "", ""
	}
	au, aErr := url.Parse(asked.Spec.HTTPReq.URL)
	ru, rErr := url.Parse(recorded.Spec.HTTPReq.URL)
	if aErr == nil && rErr == nil {
		// Compare query parameters in deterministic sorted key order,
		// redacting sensitive keys so secrets never leak into logs/reports.
		aq := au.Query()
		rq := ru.Query()
		if len(aq) > 0 || len(rq) > 0 {
			if a, r := diffURLValuesLabels(aq, rq); a != "" && r != "" {
				return a, r
			}
		}
		// Compare path segments.
		if au.Path != ru.Path {
			as := splitNonEmpty(au.Path, "/")
			rs := splitNonEmpty(ru.Path, "/")
			if len(as) == len(rs) && len(as) > 0 {
				var av, rv []string
				for i := range as {
					if as[i] != rs[i] || (len(as) <= 4 && i > 0) {
						av = append(av, sanitizeDiffText(as[i]))
						rv = append(rv, sanitizeDiffText(rs[i]))
					}
				}
				if a, r := formatValueSlicePair(av, rv); a != "" && r != "" {
					return a, r
				}
			}
			return truncateLabel(au.Path, 96), truncateLabel(ru.Path, 96)
		}
	}
	// Compare JSON body leaves (recursively) or form-encoded bodies when URLs match.
	ab := strings.TrimSpace(asked.Spec.HTTPReq.EffectiveBody())
	rb := strings.TrimSpace(recorded.Spec.HTTPReq.EffectiveBody())
	if ab != "" && rb != "" && ab != rb && len(ab) <= maxDiffJSONBodyBytes && len(rb) <= maxDiffJSONBodyBytes {
		var am, rm map[string]any
		if json.Unmarshal([]byte(ab), &am) == nil && json.Unmarshal([]byte(rb), &rm) == nil {
			if a, r := diffJSONObjectLabels(am, rm); a != "" && r != "" {
				return a, r
			}
			return "", ""
		}
		if isFormURLEncodedHTTPReq(asked.Spec.HTTPReq) || isFormURLEncodedHTTPReq(recorded.Spec.HTTPReq) {
			if af, aErr := url.ParseQuery(ab); aErr == nil && len(af) > 0 {
				if rf, rErr := url.ParseQuery(rb); rErr == nil && len(rf) > 0 {
					if a, r := diffURLValuesLabels(af, rf); a != "" && r != "" {
						return a, r
					}
				}
			}
			return "", ""
		}
		if !looksSensitiveRawText(ab) && !looksSensitiveRawText(rb) {
			return truncateLabel(ab, 96), truncateLabel(rb, 96)
		}
	}
	return "", ""
}

const (
	maxDiffJSONBodyBytes = 256 * 1024
	maxDiffJSONLeaves    = 1024
)

func isFormURLEncodedHTTPReq(req *HTTPReq) bool {
	if req == nil {
		return false
	}
	for k, v := range req.Header {
		if strings.EqualFold(k, "Content-Type") && strings.Contains(strings.ToLower(v), "application/x-www-form-urlencoded") {
			return true
		}
	}
	return false
}

func diffURLValuesLabels(aq, rq url.Values) (string, string) {
	am := make(map[string]string, len(aq))
	rm := make(map[string]string, len(rq))
	for k, vals := range aq {
		am[k] = strings.Join(vals, ",")
	}
	for k, vals := range rq {
		rm[k] = strings.Join(vals, ",")
	}
	return diffKeyValueMaps(am, rm)
}

func diffJSONObjectLabels(am, rm map[string]any) (string, string) {
	af := make(map[string]string)
	rf := make(map[string]string)
	aCount, rCount := 0, 0
	flattenJSONLeaves("", am, af, &aCount, maxDiffJSONLeaves)
	flattenJSONLeaves("", rm, rf, &rCount, maxDiffJSONLeaves)
	return diffKeyValueMaps(af, rf)
}

func diffKeyValueMaps(am, rm map[string]string) (string, string) {
	keys := make([]string, 0, len(am)+len(rm))
	seen := make(map[string]struct{}, len(am)+len(rm))
	for k := range am {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range rm {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var av, rv []string
	hasDiff := false
	for _, k := range keys {
		as := am[k]
		rs := rm[k]
		if isSensitiveDiffKey(k) {
			// Never include unchanged sensitive keys, and never emit raw
			// secret values even when a sensitive key differs.
			continue
		}
		if as != rs {
			hasDiff = true
		}
		av = append(av, sanitizeDiffText(as))
		rv = append(rv, sanitizeDiffText(rs))
	}
	if !hasDiff {
		return "", ""
	}
	return formatValueSlicePair(av, rv)
}

func isSensitiveDiffKey(key string) bool {
	low := strings.ToLower(strings.TrimSpace(key))
	if low == "" {
		return false
	}
	for _, tok := range []string{
		"password", "passwd", "pwd", "secret", "token", "api_key", "apikey",
		"api-key", "authorization", "auth", "cookie", "credential", "private_key",
		"privatekey", "access_key", "accesskey", "session_id", "sessionid",
		"jwt", "bearer", "client_secret", "ssn", "credit_card", "cvv",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func looksSensitiveRawText(s string) bool {
	low := strings.ToLower(s)
	for _, tok := range []string{
		"password", "passwd", "secret", "token", "api_key", "apikey",
		"authorization", "bearer ", "cookie", "private_key", "access_key",
		"sk-", "ghp_", "eyj",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func flattenJSONLeaves(prefix string, v any, out map[string]string, count *int, limit int) {
	if *count >= limit {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 && prefix != "" {
			out[prefix] = "{}"
			*count++
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if *count >= limit {
				return
			}
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			flattenJSONLeaves(next, x[k], out, count, limit)
		}
	case []any:
		if len(x) == 0 && prefix != "" {
			out[prefix] = "[]"
			*count++
			return
		}
		for i, val := range x {
			if *count >= limit {
				return
			}
			next := fmt.Sprintf("%s[%d]", prefix, i)
			flattenJSONLeaves(next, val, out, count, limit)
		}
	default:
		if prefix != "" {
			out[prefix] = formatCompactScalar(x)
			*count++
		}
	}
}

func formatValueSlicePair(av, rv []string) (string, string) {
	if len(av) == 0 || len(rv) == 0 {
		return "", ""
	}
	same := len(av) == len(rv)
	if same {
		for i := range av {
			if av[i] != rv[i] {
				same = false
				break
			}
		}
	}
	if same {
		return "", ""
	}
	if len(av) <= 4 && len(rv) <= 4 {
		return truncateLabel(strings.Join(av, "/"), 96), truncateLabel(strings.Join(rv, "/"), 96)
	}
	var da, dr []string
	n := len(av)
	if len(rv) < n {
		n = len(rv)
	}
	for i := 0; i < n; i++ {
		if av[i] != rv[i] {
			da = append(da, av[i])
			dr = append(dr, rv[i])
		}
	}
	if len(da) == 0 {
		return truncateLabel(strings.Join(av, "/"), 96), truncateLabel(strings.Join(rv, "/"), 96)
	}
	return truncateLabel(strings.Join(da, "/"), 96), truncateLabel(strings.Join(dr, "/"), 96)
}

func formatCompactScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return sanitizeDiffText(x)
	case []byte:
		if !utf8.Valid(x) || bytesHasNUL(x) {
			return fmt.Sprintf("<binary %d bytes>", len(x))
		}
		return sanitizeDiffText(string(x))
	default:
		return sanitizeDiffText(fmt.Sprint(x))
	}
}

func bytesHasNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

func sanitizeSlice(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = sanitizeDiffText(s)
	}
	return out
}

// sanitizeDiffText prevents raw binary payloads, NUL bytes, ANSI escape
// sequences, and control characters from reaching Diff strings, logs, stdout,
// or YAML reports.
func sanitizeDiffText(s string) string {
	if s == "" {
		return ""
	}
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return fmt.Sprintf("<binary %d bytes>", len(s))
	}
	var b strings.Builder
	b.Grow(len(s))
	ctrl := 0
	total := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			ctrl++
			total++
			// Strip CSI ANSI escape sequence (ESC [ ... final byte).
			i++
			if i < len(s) && s[i] == '[' {
				i++
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
			}
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		total++
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r):
			ctrl++
		default:
			b.WriteRune(r)
		}
	}
	if total > 0 && ctrl*5 > total {
		return fmt.Sprintf("<binary %d bytes>", len(s))
	}
	return strings.TrimSpace(b.String())
}

func splitNonEmpty(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func truncateLabel(s string, maxRunes int) string {
	s = sanitizeDiffText(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}
