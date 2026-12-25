package replay

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// unmadeCallReason tags TestFailure rows representing a recorded test-driven
// outgoing call that was not observed during a passing test's window in
// default mode (and was not consumed anywhere else in the test set). Kept
// separate from ErrMockNotFound so GetFailures() and existing mapping/mismatch
// tests remain untouched while PrintOutgoingDiffTable renders both in one
// unified, deduplicated OUTGOING CALL DIFFS table.
const unmadeCallReason = models.ParserErrorType("unmade_recorded_call")

const unmadeCallFieldsText = "not seen in this test's window"

// SetUnmadeOutgoingCalls replaces the recorded-but-unmade outgoing-call rows
// for (testSetID, testID). Calling with an empty slice clears the entry so a
// --retry-passing cycle that recovers leaves no stale row. Retention is
// bounded by the store's unmade entry and byte budgets while preserving exact
// dropped counts for summary output.
func (tfs *TestFailureStore) SetUnmadeOutgoingCalls(testSetID, testID string, rows []TestFailure) {
	if tfs == nil {
		return
	}
	key := [2]string{testSetID, testID}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()

	if prev, ok := tfs.unmadeCalls[key]; ok {
		tfs.unmadeEntryCount -= len(prev)
		for _, r := range prev {
			tfs.unmadeByteCount -= estimateTestFailureBytes(r)
		}
		delete(tfs.unmadeCalls, key)
	}
	delete(tfs.unmadeDroppedByKey, key)

	if len(rows) == 0 {
		return
	}

	maxEntries, maxBytes := tfs.unmadeLimits()
	var kept []TestFailure
	dropped := 0
	for _, row := range rows {
		sz := estimateTestFailureBytes(row)
		if tfs.unmadeEntryCount >= maxEntries || tfs.unmadeByteCount+sz > maxBytes {
			dropped++
			continue
		}
		kept = append(kept, row)
		tfs.unmadeEntryCount++
		tfs.unmadeByteCount += sz
	}

	if len(kept) > 0 {
		if tfs.unmadeCalls == nil {
			tfs.unmadeCalls = make(map[[2]string][]TestFailure)
		}
		tfs.unmadeCalls[key] = kept
		if dropped > 0 {
			if tfs.unmadeDroppedByKey == nil {
				tfs.unmadeDroppedByKey = make(map[[2]string]int)
			}
			tfs.unmadeDroppedByKey[key] = dropped
		}
		return
	}
	// None of this key's rows fit in the store; fold the exact dropped count
	// into the overflow counter so unmadeDroppedByKey itself cannot grow
	// unboundedly across distinct (testSetID, testID) keys.
	tfs.unmadeDroppedOverflow += dropped
}

// DroppedUnmadeOutgoingCalls reports the exact number of unmade outgoing-call
// rows omitted due to the store's entry or byte budget.
func (tfs *TestFailureStore) DroppedUnmadeOutgoingCalls() int {
	if tfs == nil {
		return 0
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	total := tfs.unmadeDroppedOverflow
	for _, n := range tfs.unmadeDroppedByKey {
		total += n
	}
	return total
}

// UnmadeBytes reports the estimated byte size currently retained in the
// unmade-calls map.
func (tfs *TestFailureStore) UnmadeBytes() int {
	if tfs == nil {
		return 0
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	return tfs.unmadeByteCount
}

// AppendUnmadeOutgoingCalls merges additional unmade outgoing-call rows into
// (testSetID, testID) without overwriting existing rows recorded during the
// per-test loop.
func (tfs *TestFailureStore) AppendUnmadeOutgoingCalls(testSetID, testID string, rows []TestFailure) {
	if tfs == nil || len(rows) == 0 {
		return
	}
	key := [2]string{testSetID, testID}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	if tfs.unmadeCalls == nil {
		tfs.unmadeCalls = make(map[[2]string][]TestFailure)
	}
	tfs.unmadeCalls[key] = append(tfs.unmadeCalls[key], rows...)
}

// GetUnmadeOutgoingCalls returns all recorded-but-unmade outgoing-call rows in
// deterministic (TestSetID, TestID) order.
func (tfs *TestFailureStore) GetUnmadeOutgoingCalls() []TestFailure {
	if tfs == nil {
		return nil
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	if len(tfs.unmadeCalls) == 0 {
		return nil
	}
	keys := make([][2]string, 0, len(tfs.unmadeCalls))
	for k := range tfs.unmadeCalls {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	out := make([]TestFailure, 0, tfs.unmadeEntryCount)
	for _, k := range keys {
		out = append(out, tfs.unmadeCalls[k]...)
	}
	return out
}

// PruneConsumedUnmadeOutgoingCalls removes any unmade outgoing-call rows for
// testSetID whose recorded mock WAS consumed anywhere during the test set
// (e.g., an async / linger-batched Kafka Produce flushed after the HTTP
// response was written).
func (tfs *TestFailureStore) PruneConsumedUnmadeOutgoingCalls(testSetID string, consumed map[string]models.MockState) {
	if tfs == nil || len(consumed) == 0 {
		return
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	for key, rows := range tfs.unmadeCalls {
		if key[0] != testSetID {
			continue
		}
		kept := rows[:0]
		for _, row := range rows {
			if row.MismatchReport != nil && row.MismatchReport.ClosestMock != "" {
				if _, wasConsumed := consumed[row.MismatchReport.ClosestMock]; wasConsumed {
					tfs.unmadeEntryCount--
					tfs.unmadeByteCount -= estimateTestFailureBytes(row)
					continue
				}
			}
			kept = append(kept, row)
		}
		if len(kept) == 0 {
			delete(tfs.unmadeCalls, key)
			if n := tfs.unmadeDroppedByKey[key]; n > 0 {
				tfs.unmadeDroppedOverflow += n
				delete(tfs.unmadeDroppedByKey, key)
			}
		} else {
			tfs.unmadeCalls[key] = kept
		}
	}
}

// isTestDrivenOutgoingMock reports whether m represents a recorded outgoing
// call driven by a test request (as opposed to startup/session handshakes,
// carry-over, broker message deliveries, idle/undelivered answers, or
// background consumer-group/broker coordination calls such as Kafka
// OffsetFetch, OffsetCommit, JoinGroup, SyncGroup, Heartbeat, Metadata, etc.).
// Used identically for both mapped and unmapped sets so default-mode reporting
// never produces false alarms and stays consistent across replay modes.
func isTestDrivenOutgoingMock(m *models.Mock) bool {
	if m == nil || m.Name == "" {
		return false
	}
	if isReusableTierMock(m) || models.IsCarryOver(m) || models.IsMessageDelivery(m) || m.IsUndelivered() {
		return false
	}
	wm := models.NewWindowedMock(m)
	if !wm.TestMock || wm.Idle {
		return false
	}
	if m.Kind == models.KAFKA {
		return isKafkaProduceMock(m)
	}
	return true
}

const kafkaProduceAPIKey = 0

// isKafkaProduceMock reports whether a Kafka mock is a Produce call (API key 0).
// Consumer-group and broker coordination calls (OffsetFetch, OffsetCommit,
// JoinGroup, SyncGroup, Heartbeat, FindCoordinator, Metadata, ApiVersions,
// ListOffsets, Fetch, etc.) fire on background consumer timers and can land
// inside a test's recorded window purely by timing, so they are never treated
// as test-driven outgoing calls.
func isKafkaProduceMock(m *models.Mock) bool {
	if m == nil || m.Kind != models.KAFKA {
		return false
	}
	if md := m.Spec.Metadata; md != nil {
		if api := strings.TrimSpace(md["kafka_api_name"]); api != "" {
			return strings.EqualFold(api, "Produce")
		}
		if api := strings.TrimSpace(md["apiKey"]); api != "" {
			return strings.EqualFold(api, "Produce") || api == "0"
		}
	}
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			data := strings.TrimSpace(msg.Data)
			if data == "" {
				continue
			}
			var frame struct {
				APIKeyName string `json:"apiKeyName"`
				Header     struct {
					APIKey *int `json:"apiKey"`
				} `json:"header"`
			}
			if err := json.Unmarshal([]byte(data), &frame); err != nil {
				continue
			}
			if frame.APIKeyName != "" {
				return strings.EqualFold(frame.APIKeyName, "Produce")
			}
			if frame.Header.APIKey != nil {
				return *frame.Header.APIKey == kafkaProduceAPIKey
			}
		}
	}
	return false
}

// filterTestDrivenUnconsumed keeps only unconsumed mocks that represent
// test-driven outgoing calls according to lookup (same rule for mapped and
// unmapped sets).
func filterTestDrivenUnconsumed(missing []models.UnconsumedMock, lookup map[string]mockDisplayInfo) []models.UnconsumedMock {
	if len(missing) == 0 {
		return nil
	}
	out := make([]models.UnconsumedMock, 0, len(missing))
	for _, m := range missing {
		info, ok := lookup[m.Name]
		if ok && !info.testDriven {
			continue
		}
		out = append(out, m)
	}
	return out
}

// deriveRecordedWindowExpected derives per-test expected mocks from the
// recorded test windows and loaded per-test mocks for unmapped / auto-replay
// runs (where mappings.yaml does not exist yet). Only test-driven mocks
// unambiguously inside a single non-overlapping test window are included.
func deriveRecordedWindowExpected(
	testCases []*models.TestCase,
	mocks []*models.Mock,
	backgroundExcluded []string,
) map[string][]models.MockEntry {
	if len(testCases) == 0 || len(mocks) == 0 {
		return nil
	}
	excluded := make(map[string]bool, len(backgroundExcluded))
	for _, n := range backgroundExcluded {
		excluded[n] = true
	}
	windows := recordedTestWindows(testCases)
	if len(windows) == 0 {
		return nil
	}
	windowed := make([]models.WindowedMock, 0, len(mocks))
	for _, m := range mocks {
		if m == nil || m.Name == "" || excluded[m.Name] {
			continue
		}
		if !isTestDrivenOutgoingMock(m) {
			continue
		}
		wm := models.NewWindowedMock(m)
		if wm.At.IsZero() {
			continue
		}
		windowed = append(windowed, wm)
	}
	if len(windowed) == 0 {
		return nil
	}
	derived := models.DeriveWindowMappings(windows, windowed)
	out := make(map[string][]models.MockEntry, len(derived.Tests))
	for _, tc := range derived.Tests {
		var unambiguous []models.MockEntry
		for _, e := range tc.Mocks {
			if e.Group != "" {
				continue
			}
			unambiguous = append(unambiguous, e)
		}
		if len(unambiguous) > 0 {
			out[tc.ID] = unambiguous
		}
	}
	return out
}

// buildUnmadeOutgoingCallRows builds TestFailure rows for recorded test-driven
// outgoing calls that went unobserved during a passing test's window in
// default mode.
func buildUnmadeOutgoingCallRows(
	testSetID, testID string,
	missing []models.UnconsumedMock,
	lookup map[string]mockDisplayInfo,
) []TestFailure {
	missing = filterTestDrivenUnconsumed(missing, lookup)
	if len(missing) == 0 {
		return nil
	}
	rows := make([]TestFailure, 0, len(missing))
	for _, m := range missing {
		info := lookup[m.Name]
		proto := strings.TrimSpace(info.protocol)
		if proto == "" {
			proto = strings.TrimSpace(m.Kind)
		}
		summary := shapeUnmadeSummary(proto, info.summaryOf(), m.Name)
		dest := unmadeDestination(info)
		rows = append(rows, TestFailure{
			TestSetID:     testSetID,
			TestID:        testID,
			FailureReason: unmadeCallReason,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      proto,
				ActualSummary: summary,
				Destination:   dest,
				ClosestMock:   m.Name,
			},
		})
	}
	return rows
}

// shapeUnmadeSummary shapes a recorded mock's summary for an unmade outgoing
// call row (both the console OUTGOING CALL DIFFS table and the WARN log's
// unmade_calls field) so credentials, URL userinfo, query parameters (such as
// SQS MessageBody), SQL literals, MongoDB document values, and Redis/Generic
// operands are never printed.
//
//   - HTTP/HTTPS/HTTP2: METHOD + URLPathShape via models.MissLogShape (matching
//     the HTTP matcher's miss rows; no userinfo, no query, no path values).
//   - gRPC / SQL (MySQL, Postgres*) / MongoDB: models.MissLogShape (CallShape).
//   - Kafka: CommandName + KeyShape(topic), dropping trailing operands/secrets.
//   - DNS: HostShape of the queried name (no tenant labels).
//   - Redis: CommandName of the first token only (never keys or values).
//   - Generic / other: mockName fallback (opaque operations are never printed).
func shapeUnmadeSummary(proto, rawSummary, mockName string) string {
	summary := stripProtocolPrefix(proto, strings.TrimSpace(rawSummary))
	if summary == "" {
		return mockName
	}
	if shaped := strings.TrimSpace(models.MissLogShape(&models.MockMismatchReport{
		Protocol:      proto,
		ActualSummary: summary,
	})); shaped != "" {
		return shaped
	}
	switch {
	case strings.EqualFold(proto, string(models.KAFKA)):
		fields := strings.Fields(summary)
		if len(fields) > 0 {
			if cmd := models.CommandName(fields[0]); cmd != "" {
				if len(fields) >= 2 {
					if topic := models.KeyShape(fields[1]); topic != "" {
						return cmd + " " + topic
					}
				}
				return cmd
			}
		}
	case strings.EqualFold(proto, string(models.DNS)):
		fields := strings.Fields(summary)
		if len(fields) == 1 {
			if host := models.HostShape(fields[0]); host != "" {
				return host
			}
		} else if len(fields) >= 2 && isDNSRecordType(fields[0]) {
			if host := models.HostShape(fields[1]); host != "" {
				return fields[0] + " " + host
			}
			return fields[0]
		}
	case strings.EqualFold(proto, string(models.REDIS)):
		fields := strings.Fields(summary)
		if len(fields) > 0 {
			if cmd := models.CommandName(fields[0]); cmd != "" {
				return cmd
			}
		}
	}
	return mockName
}

// isDNSRecordType reports whether s is a DNS record type token (A, AAAA, SRV,
// CNAME, NSEC3): all uppercase ASCII letters/digits, starting with a letter.
func isDNSRecordType(s string) bool {
	if s == "" || len(s) > 16 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if (s[i] < 'A' || s[i] > 'Z') && (s[i] < '0' || s[i] > '9') {
			return false
		}
	}
	return true
}

// stripProtocolPrefix removes a leading "<protocol> " prefix emitted by
// MockSummaryFromSpec (including "MongoDB " for Mongo and "PostgreSQL " for
// Postgres* kinds) and returns "" when the summary is only the bare protocol.
func stripProtocolPrefix(proto, summary string) string {
	if summary == "" {
		return ""
	}
	prefixes := make([]string, 0, 2)
	if proto != "" {
		prefixes = append(prefixes, proto)
	}
	if strings.EqualFold(proto, string(models.Mongo)) {
		prefixes = append(prefixes, "MongoDB")
	} else if strings.HasPrefix(strings.ToLower(proto), "postgres") {
		prefixes = append(prefixes, "PostgreSQL")
	}
	for _, p := range prefixes {
		if strings.EqualFold(summary, p) {
			return ""
		}
		if len(summary) > len(p) && strings.EqualFold(summary[:len(p)], p) && summary[len(p)] == ' ' {
			return strings.TrimSpace(summary[len(p)+1:])
		}
	}
	return summary
}

// mockDestinationHost returns only a valid upstream host or host:port for mock,
// without repeating the HTTP method, path, or protocol operation token. Matches
// the Destination format used on ErrMockNotFound rows and rejects malformed
// metadata/Host values carrying userinfo, paths, queries, or IPv6 zones.
func mockDestinationHost(mock *models.Mock) string {
	if mock == nil {
		return ""
	}
	if d := strings.TrimSpace(mock.Spec.Metadata["destAddr"]); isValidDestinationHost(d, true) {
		return d
	}
	if d, ok := mock.RecordedDestination(); ok {
		d = strings.TrimSpace(d)
		if isValidDestinationHost(d, true) {
			return d
		}
	}
	return ""
}

// unmadeDestination returns the host or host:port for an unmade outgoing-call
// row, falling back to extracting the host from info.targetOf() for mocks whose
// payload was left on disk without destAddr metadata. Never repeats the method
// or operation token in the CALL cell.
func unmadeDestination(info mockDisplayInfo) string {
	if d := strings.TrimSpace(info.destination); isValidDestinationHost(d, true) {
		return d
	}
	target := strings.TrimSpace(info.targetOf())
	if target == "" {
		return ""
	}
	fields := strings.Fields(target)
	if len(fields) == 0 {
		return ""
	}
	// HTTP targets from httpTargetFromReq have shape "<METHOD> <host><path>"
	// (no scheme, no query string, no whitespace inside the URL). Only extract
	// a host for HTTP/HTTP2 mocks when the target has exactly two tokens and
	// the URL parses with a real destination host — never a path like "/charge",
	// a relative query like "charge.php?token=", a bare dotted token/JWT, or a
	// non-HTTP SQL/Redis operand.
	if (strings.EqualFold(info.protocol, string(models.HTTP)) || strings.EqualFold(info.protocol, string(models.HTTP2))) &&
		len(fields) == 2 && isUpperASCIIWord(fields[0]) {
		raw := fields[1]
		if strings.Contains(raw, "://") {
			if u, err := url.Parse(raw); err == nil && isValidDestinationHost(u.Host, false) {
				return u.Host
			}
			return ""
		}
		hostAndPath, _, _ := strings.Cut(raw, "?")
		hostAndPath, _, _ = strings.Cut(hostAndPath, "#")
		if strings.HasPrefix(raw, "/") || !strings.ContainsAny(hostAndPath, "/:") {
			return ""
		}
		if u, err := url.Parse("http://" + raw); err == nil && isValidDestinationHost(u.Host, false) {
			return u.Host
		}
		return ""
	}
	// A non-HTTP target never yields a host here: one that starts with an
	// address ("<host:port> <op...>") starts with Metadata["destAddr"], which
	// info.destination already holds (it is kept with a payload left on disk),
	// and any other target is a summary or an operation token, whose first word
	// is never an address even when it holds a colon ("session:abc:token").
	return ""
}

// isValidDestinationHost reports whether h is a syntactic host or host:port
// suitable for Destination: an IPv4 address, a zone-free bracketed IPv6
// address, or a DNS / Docker Compose hostname with optional numeric port
// 1..65535. When allowSingleLabel is true (for explicit destAddr / Host header
// metadata), a single-label service hostname like "payments" or "user_service"
// is accepted; for HTTP target fallback (allowSingleLabel=false), a host
// without a port must be dotted or "localhost". Rejects credentials, paths,
// queries, IPv6 zones, leading/trailing '-' or '_', and non-hostname
// characters ('=', spaces, etc.).
func isValidDestinationHost(h string, allowSingleLabel bool) bool {
	if h == "" || strings.ContainsAny(h, " \t\r\n/?#@%=") {
		return false
	}
	host, hasPort := h, false
	if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.HasSuffix(h, "]") {
		host, hasPort = h[:i], true
		portStr := h[i+1:]
		if portStr == "" || len(portStr) > 5 {
			return false
		}
		n := 0
		for j := 0; j < len(portStr); j++ {
			if portStr[j] < '0' || portStr[j] > '9' {
				return false
			}
			n = n*10 + int(portStr[j]-'0')
		}
		if n < 1 || n > 65535 {
			return false
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		ip := net.ParseIP(host[1 : len(host)-1])
		return ip != nil && ip.To4() == nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.To4() != nil
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 && !hasPort && !allowSingleLabel {
		return false
	}
	for i, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || label[0] == '_' || label[len(label)-1] == '_' {
			return false
		}
		hasLetter := false
		for j := 0; j < len(label); j++ {
			c := label[j]
			isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			isDigit := c >= '0' && c <= '9'
			switch {
			case isLetter:
				hasLetter = true
			case (isDigit || c == '-' || c == '_') && (hasPort || i < len(labels)-1 || allowSingleLabel):
			default:
				return false
			}
		}
		if !hasLetter {
			return false
		}
	}
	return true
}

func isUpperASCIIWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

// unmadeFromWindowExpected computes missing recorded outgoing calls for an
// unmapped (auto-replay) passing test against its recorded-window expectations.
// Kept in a helper so RunTestSet retains its single buildDepResults call site.
func unmadeFromWindowExpected(
	expected []models.MockEntry,
	consumed []models.MockState,
	reusable map[string]bool,
	kindByName map[string]models.Kind,
	lookup map[string]mockDisplayInfo,
) []models.UnconsumedMock {
	return buildDepResults(expected, consumed, true, reusable, kindByName, lookup).Missing
}

// filterUnmadeNotCoveredByDrifted drops any unmade outgoing-call row whose
// recorded mock is already named as ClosestMock on a drifted outgoing-call row
// for the same test, so a drifted call is printed once (with its field diff)
// rather than twice.
func filterUnmadeNotCoveredByDrifted(unmade, drifted []TestFailure) []TestFailure {
	if len(unmade) == 0 {
		return nil
	}
	covered := make(map[[3]string]bool, len(drifted))
	for _, f := range drifted {
		if f.MismatchReport != nil && f.MismatchReport.ClosestMock != "" {
			covered[[3]string{f.TestSetID, f.TestID, f.MismatchReport.ClosestMock}] = true
		}
	}
	out := make([]TestFailure, 0, len(unmade))
	for _, u := range unmade {
		if u.MismatchReport != nil && u.MismatchReport.ClosestMock != "" {
			if covered[[3]string{u.TestSetID, u.TestID, u.MismatchReport.ClosestMock}] {
				continue
			}
		}
		out = append(out, u)
	}
	return out
}

// unmadeCallDescriptions returns a compact, deduplicated summary list of
// unmade recorded outgoing calls for structured Warn logs. Destination DNS
// hostnames are shaped via models.HostShape so tenant subdomains and IPv6
// zones never reach log sinks (while the console table keeps hosts whole).
func unmadeCallDescriptions(rows []TestFailure) []string {
	if len(rows) == 0 {
		return nil
	}
	counts := make(map[string]int, len(rows))
	order := make([]string, 0, len(rows))
	for _, f := range rows {
		report := f.MismatchReport
		if report != nil && report.Destination != "" {
			cp := *report
			cp.Destination = models.HostShape(cp.Destination)
			report = &cp
		}
		callText, _ := formatOutgoingCallText(report)
		label := fmt.Sprintf("%s/%s: %s", f.TestSetID, f.TestID, callText)
		if counts[label] == 0 {
			order = append(order, label)
		}
		counts[label]++
	}
	sort.Strings(order)
	out := make([]string, 0, len(order))
	for _, label := range order {
		if n := counts[label]; n > 1 {
			out = append(out, fmt.Sprintf("%s (x%d)", label, n))
		} else {
			out = append(out, label)
		}
	}
	return out
}

// withoutMessageDeliveries filters test-window broker message deliveries
// (recorded at or after firstTestStart, or without a pre-test timestamp) out of
// startup states passed to setStartupMocks so an early-consumed test-N delivery
// is never baked into mappings.yaml's STARTUP section. Genuine pre-test-1 boot
// deliveries recorded strictly before firstTestStart remain in STARTUP (while
// still being spent once at boot and never re-armed into test 1).
func withoutMessageDeliveries(states []models.MockState, lookup map[string]mockDisplayInfo, firstTestStart time.Time) []models.MockState {
	if len(states) == 0 || len(lookup) == 0 {
		return states
	}
	out := make([]models.MockState, 0, len(states))
	for _, m := range states {
		info := lookup[m.Name]
		if info.messageDelivery {
			recAt := info.recordedAtOf()
			if firstTestStart.IsZero() || recAt.IsZero() || !recAt.Before(firstTestStart) {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// joinDepLogSummaryAndHost joins a call's shape and its destination as a
// dependency row names them: "<shape> -> <host>".
func joinDepLogSummaryAndHost(summary, host string) string {
	switch {
	case summary != "" && host != "":
		return summary + " -> " + host
	case summary != "":
		return summary
	default:
		return host
	}
}
