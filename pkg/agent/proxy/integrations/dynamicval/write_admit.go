package dynamicval

import (
	"net/netip"
	"strings"
	"time"
)

// AdmitBareReceiptWriteDiff reports whether a differing scalar value pair
// (recorded -> live) at field on a write with a bare receipt belongs to the
// strict positive admit list rather than falling through via VerdictUnclear.
//
// Admitted classes:
//  1. Non-deterministic UUID (standard 36-char or dashless 32-char).
//  2. ULID, ObjectID, or KSUID (embedded creation timestamp must fit the clock
//     when recordedAt is non-zero).
//  3. High-entropy mixed hex identifier of 16 or more hex digits (rejects <16
//     hex such as 12-hex container IDs, all-digit strings, IBANs, deterministic
//     UUID v3/v5, and denied digest/checksum fields).
//  4. A timestamp or calendar date fitting the clock shift (recordedAt -> now),
//     including a full timestamp with identical time of day whose date moved by
//     the exact calendar-day shift, or a measured duration/latency value at a
//     measured field.
//  5. A host/container/pod owner value on a known distributed lock-table owner
//     field (e.g. ShedLock locked_by, Quartz instance_name, k8s holder_identity),
//     requiring BOTH a known lock-owner field name AND a valid host/container
//     owner shape on both sides, or a renewal time column of a known lock table
//     (field name WITH table) where live and recorded timestamps are at most
//     10 minutes apart for frozen-clock renewals.
//
// Everything else (ordinary numbers, prefixed entity codes such as order-N,
// 12-hex container IDs outside lock-owner fields, private IPs outside
// lock-owner fields, wrapped tokens such as sess:<uuid>, weekday numbers,
// date-prefixed batch numbers, fixed birth dates, off-clock dates, credentials,
// and mismatched kinds) is refused.
func AdmitBareReceiptWriteDiff(field, recorded, live string, recordedAt time.Time) bool {
	return AdmitBareReceiptWriteDiffWithOptions(field, recorded, live, Options{
		FieldName:  field,
		RecordedAt: recordedAt,
	})
}

// AdmitBareReceiptWriteDiffWithOptions is the Options-aware form of
// AdmitBareReceiptWriteDiff for callers that supply a simulated clock (Now),
// application timezone (AppZone), or origin-index callbacks.
func AdmitBareReceiptWriteDiffWithOptions(field, recorded, live string, opts Options) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if len(recorded) > MaxJWTLen || len(live) > MaxJWTLen {
		return false
	}
	if opts.FieldName == "" {
		opts.FieldName = field
	}
	if opts.MockReplay || opts.IndexIncomplete {
		return false
	}
	if isBareReceiptWriteSecretField(opts.FieldName) || IsDeniedDigestFieldName(opts.FieldName) {
		return false
	}
	if isKnownPair(opts, recorded, live) || isAnsweredBeforeRec(opts, recorded) {
		return false
	}

	// 1-3. Bare structured app-minted IDs (UUID, ULID, ObjectID, KSUID) and
	// 16+ hex identifiers.
	if matchBareReceiptStructuredOrHexID(recorded, live, opts) {
		return true
	}

	// 4. Clock-anchored timestamp/date fitting recordedAt -> now (including
	// fixed-offset calendar dates such as today+30d and full timestamps whose
	// time of day is identical and date moved by the exact calendar-day shift),
	// or a measured duration/latency pair whose non-measured text matches
	// identically.
	if !opts.RecordedAt.IsZero() && (MatchTimestamp(recorded, live, opts) ||
		matchBareReceiptClockDateOffset(recorded, live, opts) ||
		matchBareReceiptClockTimestampDateOffset(recorded, live, opts)) {
		return true
	}
	if isBareReceiptMeasuredDiff(opts.FieldName, recorded, live) {
		return true
	}

	// 5. Host/container/pod owner or frozen-clock renewal time column (<=10m
	// apart, field name WITH table) of a known distributed lock table.
	if isKnownLockOwnerField(opts.FieldName) &&
		isLockOwnerHostOrContainerShape(recorded) &&
		isLockOwnerHostOrContainerShape(live) {
		return true
	}
	if !opts.RecordedAt.IsZero() && matchBareReceiptLockTableTime(opts.FieldName, recorded, live, opts.RecordedAt) {
		return true
	}

	return false
}

func matchBareReceiptStructuredOrHexID(recVal, liveVal string, opts Options) bool {
	if isValidIBAN(recVal) || isValidIBAN(liveVal) {
		return false
	}
	// Reject deterministic UUID v3/v5 and malformed UUID syntax unconditionally.
	if (isAnyUUIDSyntax(recVal) && !IsUUID(recVal)) || (isAnyUUIDSyntax(liveVal) && !IsUUID(liveVal)) {
		return false
	}
	if isDeterministicUUIDNoDash(recVal) || isDeterministicUUIDNoDash(liveVal) {
		return false
	}

	if kind, ok := matchBareStructuredIDInner(recVal, liveVal, true); ok {
		if checkEmbeddedIDTimestamps(kind, recVal, liveVal, opts) {
			return true
		}
		// A random 24-hex nonce (96-bit hex) can decode to a non-historical
		// timestamp far outside real Mongo ObjectID years; allow it as 16+ hex
		// only when neither side looks like a stored historical ObjectID
		// (2012..now+1h).
		if kind == KindObjectID &&
			!isPlausibleHistoricalObjectID(recVal, opts) &&
			!isPlausibleHistoricalObjectID(liveVal, opts) &&
			isHexIDPairAllowed(recVal, liveVal) &&
			diffHexPositions(recVal, liveVal) >= 6 {
			return true
		}
		// A random 32-hex trace ID (~0.22% of random draws) can hit UUID v1/v6/v7
		// nibble patterns; allow as 32-hex when it is dashless and high-diff.
		if kind == KindUUID && len(recVal) == 32 && len(liveVal) == 32 &&
			isHexIDPairAllowed(recVal, liveVal) &&
			diffHexPositions(recVal, liveVal) >= 6 {
			return true
		}
		return false
	}

	// Longer mixed-hex random tokens (>32..128 hex, e.g. 40-hex or 64-hex
	// nonces/trace IDs) on non-digest fields, requiring full-width entropy so
	// fixed-prefix tokens with a short changing tail stay refused.
	if len(recVal) == len(liveVal) && len(recVal) > MaxHexIDLen && len(recVal) <= 128 &&
		isMixedHex(recVal) && isMixedHex(liveVal) &&
		hasEnoughHexDistinct(recVal, 4) && hasEnoughHexDistinct(liveVal, 4) &&
		diffHexPositions(recVal, liveVal) >= 6 &&
		commonPrefixLen(recVal, liveVal)+commonSuffixLen(recVal, liveVal) < len(recVal)/2 {
		return true
	}

	return false
}

func isBareReceiptMeasuredDiff(fieldName, recorded, live string) bool {
	if fieldName != "" &&
		isMeasuredNumberValue(recorded) &&
		isMeasuredNumberValue(live) &&
		isMeasuredNumberFieldName(fieldName, recorded, live) {
		return true
	}
	cls := classifyDurationTextDiff(fieldName, recorded, live)
	return cls == durationTextMeasured || cls == durationTextMeasuredUnit
}

func matchBareReceiptClockDateOffset(recorded, live string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	recDK := plainDateKind(recorded)
	if recDK == plainDateNone || recDK != plainDateKind(live) {
		return false
	}
	layout := recDK.layout()
	if layout == "" {
		return false
	}
	recDate, err1 := time.ParseInLocation(layout, recorded, time.UTC)
	liveDate, err2 := time.ParseInLocation(layout, live, time.UTC)
	if err1 != nil || err2 != nil {
		return false
	}
	now := opts.Now
	origNowLoc := time.Local
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	if sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, origNowLoc, 400) {
		return true
	}
	if opts.AppZone != nil && sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, opts.AppZone, 400) {
		return true
	}
	return false
}

const lockTableFrozenClockMaxGap = 10 * time.Minute

func hasExplicitTimestampZone(f tsFormat) bool {
	return hasExplicitDateTimeZone(f) ||
		f == tsFormatHTTPDate ||
		f == tsFormatUnixDate ||
		f == tsFormatRubyDate
}

// isSignedAllZeroOffsetToken reports whether s is a standard signed numeric
// zero-offset UTC token such as "+0", "-0", "+00", "-00", "+0000", "-0000",
// "+00:00", or "-00:00".
func isSignedAllZeroOffsetToken(s string) bool {
	if s == "+00:00" || s == "-00:00" {
		return true
	}
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

// isSyntheticZeroOffsetZone reports whether t carries an unknown named timezone
// abbreviation (such as "IST", "EST", or "PST" parsed on a host in another
// zone) for which Go's time.Parse fabricated a zero-offset FixedZone(abbr, 0).
// Real UTC/zero-offset zones ("", "UTC", "GMT", "Z", signed all-zero numeric
// offsets such as "+0000"/"-0000"/"-00" with optional "GMT"/"UTC" prefix, or
// time.Local when the host timezone itself has offset 0 such as "WET") return
// false.
func isSyntheticZeroOffsetZone(t time.Time) bool {
	name, off := t.Zone()
	if off != 0 {
		return false
	}
	switch name {
	case "", "UTC", "GMT", "Z":
		return false
	}
	if isSignedAllZeroOffsetToken(name) {
		return false
	}
	if rest, ok := strings.CutPrefix(name, "GMT"); ok && isSignedAllZeroOffsetToken(rest) {
		return false
	}
	if rest, ok := strings.CutPrefix(name, "UTC"); ok && isSignedAllZeroOffsetToken(rest) {
		return false
	}
	return t.Location() != time.Local
}

// matchBareReceiptClockTimestampDateOffset admits a full date-time timestamp
// pair whose time of day (hour, minute, second, sub-second) and zone offset are
// identical and whose calendar date moved by the exact calendar-day shift
// between opts.RecordedAt and now (same 400-day bound and timezone rule as
// matchBareReceiptClockDateOffset).
func matchBareReceiptClockTimestampDateOffset(recorded, live string, opts Options) bool {
	if opts.RecordedAt.IsZero() {
		return false
	}
	recTime, recFmt := parseTimestamp(recorded, time.UTC)
	liveTime, liveFmt := parseTimestamp(live, time.UTC)
	if recFmt == tsFormatNone || recFmt != liveFmt || isNumericEpochFormat(recFmt) {
		return false
	}
	if recFmt == tsFormatCompactDateTime && isNonCalendarFieldName(opts.FieldName) {
		return false
	}
	if recTime.Hour() != liveTime.Hour() ||
		recTime.Minute() != liveTime.Minute() ||
		recTime.Second() != liveTime.Second() ||
		recTime.Nanosecond() != liveTime.Nanosecond() {
		return false
	}
	if hasExplicitTimestampZone(recFmt) &&
		(isSyntheticZeroOffsetZone(recTime) || isSyntheticZeroOffsetZone(liveTime)) {
		return false
	}
	_, recZoneOff := recTime.Zone()
	_, liveZoneOff := liveTime.Zone()
	if recZoneOff != liveZoneOff {
		return false
	}
	recDate := time.Date(recTime.Year(), recTime.Month(), recTime.Day(), 0, 0, 0, 0, time.UTC)
	liveDate := time.Date(liveTime.Year(), liveTime.Month(), liveTime.Day(), 0, 0, 0, 0, time.UTC)
	if recDate.Equal(liveDate) {
		return false
	}
	now := opts.Now
	origNowLoc := time.Local
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		origNowLoc = now.Location()
	}
	if hasExplicitTimestampZone(recFmt) {
		zoneLoc := time.UTC
		if recZoneOff != 0 {
			zoneLoc = fixedOffsetLocation(recZoneOff)
		}
		return sameCalendarDayDistanceInClock(
			recDate, liveDate,
			opts.RecordedAt.In(zoneLoc),
			now.In(zoneLoc),
			400,
		)
	}
	if sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, origNowLoc, 400) {
		return true
	}
	if opts.AppZone != nil && sameCalendarDayDistance(recDate, liveDate, opts.RecordedAt, now, opts.AppZone, 400) {
		return true
	}
	return false
}

// matchBareReceiptLockTableTime admits a frozen-clock timestamp renewal on a
// known time column of a known distributed lock table (requiring fieldName WITH
// table) when live and recorded parse as the same timestamp format, stay within
// MaxRelativeTimeOffset of recordedAt (rejecting fixed birth dates), and are at
// most 10 minutes apart.
func matchBareReceiptLockTableTime(fieldName, recorded, live string, recordedAt time.Time) bool {
	if recordedAt.IsZero() || !isKnownLockTimeField(fieldName) {
		return false
	}
	recTime, recFmt := parseTimestamp(recorded, time.UTC)
	liveTime, liveFmt := parseTimestamp(live, time.UTC)
	if recFmt == tsFormatNone || recFmt != liveFmt {
		return false
	}
	if hasExplicitTimestampZone(recFmt) &&
		(isSyntheticZeroOffsetZone(recTime) || isSyntheticZeroOffsetZone(liveTime)) {
		return false
	}
	if !withinDuration(recTime.Sub(recordedAt), MaxRelativeTimeOffset) ||
		!withinDuration(liveTime.Sub(recordedAt), MaxRelativeTimeOffset) {
		return false
	}
	return withinDuration(liveTime.Sub(recTime), lockTableFrozenClockMaxGap)
}

func isPlausibleHistoricalObjectID(s string, opts Options) bool {
	t, hasTime, valid := extractEmbeddedIDTime(KindObjectID, s)
	if !hasTime || !valid {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	minHist := time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC)
	return !t.Before(minHist) && !t.After(now.Add(idCreationWindow))
}

func isBareReceiptWriteSecretField(fieldName string) bool {
	leaf := strings.ToLower(strings.TrimSpace(leafFieldName(fieldName)))
	if leaf == "" {
		return false
	}
	switch leaf {
	case "password", "passwd", "passphrase", "secret", "client_secret",
		"api_key", "apikey", "authorization", "cookie", "set-cookie",
		"access_token", "refresh_token", "id_token", "bearer", "credential", "credentials":
		return true
	}
	return strings.Contains(leaf, "password") ||
		strings.Contains(leaf, "passwd") ||
		strings.Contains(leaf, "passphrase") ||
		strings.Contains(leaf, "secret")
}

var lockIdentQuoteReplacer = strings.NewReplacer(`"`, "", "`", "", "'", "")

func splitLockTableAndColumn(fieldName string) (lockTable, col string) {
	raw := strings.ToLower(strings.TrimSpace(fieldName))
	if raw == "" {
		return "", ""
	}
	if idx := strings.IndexByte(raw, '['); idx > 0 {
		raw = raw[:idx]
	}
	// Strip quotes/backticks around SQL identifiers (e.g. "shedlock"."locked_by").
	if strings.ContainsAny(raw, "\"`'") {
		raw = lockIdentQuoteReplacer.Replace(raw)
	}
	if raw == "" {
		return "", ""
	}

	dot := strings.LastIndexAny(raw, "./")
	if dot < 0 {
		return "", raw
	}
	col = raw[dot+1:]
	if col == "" {
		return "", ""
	}
	sep := raw[dot]
	prefix := raw[:dot]
	if prefix == "" {
		return "", col
	}

	// K8s Lease nesting: "<table[.or/key]>.spec.<col>" (dot-separated column).
	if sep == '.' && strings.HasSuffix(prefix, ".spec") {
		prefix = strings.TrimSuffix(prefix, ".spec")
		if prefix == "" {
			return "", col
		}
	}

	// 1. Direct table qualifier: "<table>.<col>", "<table>/<col>", or
	//    SQL "<schema>.<table>.<col>" where the lock table is the immediate
	//    parent segment before the final separator.
	lastSep := strings.LastIndexAny(prefix, "./:")
	parent := prefix
	if lastSep >= 0 {
		parent = prefix[lastSep+1:]
	}
	if parent != "" && isKnownLockTableName(parent) {
		return parent, col
	}

	// 2. Single key segment after '/' or ':' when the column is dot-separated:
	//    "locks/job1.locked_at", "locks/job1.owner", "shedlock:job1.locked_at",
	//    or "leases/my-lock.spec.renew_time". Dot-separated child tables
	//    ("locks.orders.owner") and deeper REST paths ("leases/api/customers.host")
	//    never match.
	if sep == '.' && lastSep > 0 && (prefix[lastSep] == '/' || prefix[lastSep] == ':') && parent != "" {
		beforeKey := prefix[:lastSep]
		prevSep := strings.LastIndexAny(beforeKey, "./:")
		tableSeg := beforeKey
		if prevSep >= 0 {
			tableSeg = beforeKey[prevSep+1:]
		}
		if tableSeg != "" && isKnownLockTableName(tableSeg) {
			return tableSeg, col
		}
	}

	return "", col
}

// isKnownLockOwnerField reports whether fieldName identifies the lock/lease
// owner column of a known distributed lock table (ShedLock, Quartz, Kubernetes
// Lease, or explicitly named lock/lease owner columns). Generic fields such as
// "host", "hostname", "ip", or "owner" without a lock-table qualifier return
// false so ordinary host/IP/12-hex fields are never widened.
func isKnownLockOwnerField(fieldName string) bool {
	lockTable, col := splitLockTableAndColumn(fieldName)
	if col == "" {
		return false
	}

	// Unambiguously lock/lease owner column names (bare or qualified).
	switch col {
	case "locked_by", "lockedby",
		"lock_owner", "lockowner",
		"lock_holder", "lockholder",
		"lock_host", "lockhost",
		"lease_holder", "leaseholder",
		"lease_owner", "leaseowner",
		"holder_identity", "holderidentity",
		"scheduler_instance_id", "sched_instance_id",
		"quartz_instance_name", "shedlock_locked_by",
		"lock_instance_name":
		return true
	}

	// Table-qualified lock-table columns (e.g. qrtz_locks.instance_name,
	// shedlock.owner, distributed_locks.hostname, locks/job1.owner,
	// leases.spec.owner).
	if lockTable != "" {
		switch col {
		case "instance_name", "instancename",
			"instance_id", "instanceid",
			"owner", "owner_id", "holder",
			"host", "hostname", "host_name",
			"node", "node_id", "node_name",
			"worker", "worker_id", "worker_name",
			"pod", "pod_name", "container_id":
			return true
		}
	}
	return false
}

// isKnownLockTimeField reports whether fieldName is a table-qualified time
// column standing beside the known owner fields of a known distributed lock
// table (e.g. shedlock.locked_at, shedlock.lock_until, locks/job1.locked_at,
// shedlock:job1.locked_at, leases.spec.renew_time,
// qrtz_scheduler_state.last_checkin_time). Unqualified column names and
// columns on ordinary tables (such as orders.locked_at, orders/job1.locked_at,
// or own.locked_at) return false.
func isKnownLockTimeField(fieldName string) bool {
	lockTable, col := splitLockTableAndColumn(fieldName)
	if lockTable == "" || col == "" {
		return false
	}
	switch col {
	case "locked_at", "lockedat",
		"lock_until", "lockuntil",
		"lock_time", "locktime",
		"lock_expires_at", "lockexpiresat",
		"lock_expiry", "lockexpiry",
		"last_checkin_time", "lastcheckintime",
		"checkin_time", "checkintime",
		"checked_in_at", "checkedinat",
		"acquire_time", "acquiretime",
		"acquired_at", "acquiredat",
		"renew_time", "renewtime",
		"renewed_at", "renewedat",
		"lease_until", "leaseuntil",
		"leased_at", "leasedat",
		"lease_expires_at", "leaseexpiresat",
		"lease_expiry", "leaseexpiry",
		"heartbeat_at", "heartbeatat",
		"heartbeat_time", "heartbeattime",
		"last_heartbeat", "lastheartbeat",
		"last_heartbeat_at", "lastheartbeatat",
		"last_heartbeat_time", "lastheartbeattime":
		return true
	case "expires_at", "expiresat",
		"expire_at", "expireat",
		"expiration_time", "expirationtime":
		// Generic expiry columns stay refused on bare "leases"/"locks" and
		// arbitrary "*_lock"/"*_locks" tables (e.g. door_locks, business leases).
		return isExplicitDistributedLockTableName(lockTable)
	}
	if strings.HasPrefix(lockTable, "qrtz_") || strings.HasPrefix(lockTable, "quartz_") {
		switch col {
		case "fired_time", "firedtime",
			"sched_time", "schedtime",
			"next_fire_time", "nextfiretime",
			"prev_fire_time", "prevfiretime":
			return true
		}
	}
	return false
}

func isExplicitDistributedLockTableName(table string) bool {
	switch table {
	case "shedlock", "shedlocks", "shed_lock", "shed_locks",
		"distributed_lock", "distributed_locks",
		"job_lock", "job_locks",
		"scheduler_lock", "scheduler_locks",
		"leader_lock", "leader_locks",
		"lease_lock", "lease_locks",
		"cron_lock", "cron_locks",
		"task_lock", "task_locks",
		"cache_lock", "cache_locks",
		"k8s_lease", "k8s_leases",
		"kube_lease", "kube_leases",
		"leader_lease", "leader_leases",
		"lock_lease", "lock_leases",
		"distributed_lease", "distributed_leases",
		"scheduler_lease", "scheduler_leases",
		"coordination_lease", "coordination_leases":
		return true
	}
	return strings.HasPrefix(table, "qrtz_") ||
		strings.HasPrefix(table, "quartz_") ||
		strings.Contains(table, "shedlock")
}

func isKnownLockTableName(table string) bool {
	if isExplicitDistributedLockTableName(table) {
		return true
	}
	if table == "locks" || table == "leases" {
		return true
	}
	return strings.HasSuffix(table, "_locks") ||
		strings.HasSuffix(table, "_lock")
}

// isLockOwnerHostOrContainerShape reports whether s has a valid host,
// container, pod, or scheduler-instance owner shape for a known lock-owner
// column. Plain numbers, ordinary business entity codes (order-1001, inv-42),
// emails, URLs, and calendar dates are rejected.
func isLockOwnerHostOrContainerShape(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	if isUnsignedNumber(s) || plainDateKind(s) != plainDateNone || strings.Contains(s, "://") {
		return false
	}

	// 1. Docker 12-hex or 64-hex container ID.
	if isDockerContainerID12Hex(s) || (len(s) == 64 && isMixedHex(s)) {
		return true
	}

	// 2. Kubernetes pod hostname, *.pod.cluster.local, or private IP[:port].
	if _, _, _, ok := parseEphemeralContainerHostPort(s, false); ok {
		return true
	}
	if addr, err := netip.ParseAddr(s); err == nil && isPrivateContainerAddr(addr) {
		return true
	}

	// 3. Process-qualified host owner: "<host>@<pid>" (pid strictly digits,
	// rejecting email addresses such as "alice@example.com").
	if at := strings.IndexByte(s, '@'); at >= 0 {
		if at == 0 || at+1 >= len(s) || strings.IndexByte(s[at+1:], '@') >= 0 {
			return false
		}
		pid := s[at+1:]
		if len(pid) < 1 || len(pid) > 10 || !isUnsignedNumber(pid) {
			return false
		}
		return isValidLockOwnerHostname(s[:at])
	}

	// 4. Quartz AUTO instance_name: "<host><13-digit epoch ms>".
	if len(s) >= 15 {
		tail := s[len(s)-13:]
		if isUnsignedNumber(tail) && tail[0] >= '1' && tail[0] <= '2' {
			prefix := strings.TrimRight(s[:len(s)-13], "-_")
			if isValidLockOwnerHostname(prefix) {
				return true
			}
		}
	}

	// 5. Dotted FQDN / internal hostname (e.g. ip-10-0-1-12.ec2.internal,
	// worker-0.default.svc.cluster.local, host.docker.internal) or
	// infrastructure-prefixed hostname (e.g. worker-1, pod-a, node-02).
	return isValidLockOwnerHostname(s)
}

func isValidLockOwnerHostname(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	low := strings.ToLower(h)
	// Strip optional :port suffix for host:port owners.
	if colon := strings.LastIndexByte(low, ':'); colon > 0 && colon+1 < len(low) && isUnsignedNumber(low[colon+1:]) {
		low = low[:colon]
	}
	if isDockerContainerID12Hex(low) {
		return true
	}
	if _, _, _, ok := parseEphemeralContainerHostPort(low, false); ok {
		return true
	}

	// Multi-label DNS hostname (must have >= 2 valid DNS labels and an
	// alphabetic TLD/internal final label so decimal numbers/versions fail).
	if strings.ContainsRune(low, '.') {
		labels := strings.Split(low, ".")
		if len(labels) < 2 {
			return false
		}
		for _, lbl := range labels {
			if !isLowerDNSLabel(lbl) {
				return false
			}
		}
		last := labels[len(labels)-1]
		if len(last) < 2 || !isAllASCIIAlpha(last) {
			return false
		}
		return true
	}

	// Single-label container/host name: must be a valid DNS label starting
	// with a recognized infrastructure/host prefix so business entity IDs like
	// "order-1001" or "inv-42" are never accepted even on a lock-owner field.
	if !isLowerDNSLabel(low) {
		return false
	}
	first := low
	if sep := strings.IndexAny(low, "-_"); sep > 0 {
		first = low[:sep]
	}
	switch first {
	case "host", "node", "pod", "worker", "runner", "scheduler", "sched",
		"cron", "container", "docker", "k8s", "kube", "ec2", "ip",
		"vm", "box", "srv", "server", "instance", "app", "web", "api",
		"svc", "service", "backend", "consumer", "processor", "daemon",
		"agent", "master", "leader", "replica", "localhost":
		return true
	}
	return false
}
