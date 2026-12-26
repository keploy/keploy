package dynamicval

import (
	"strings"
	"sync"
	"time"
)

const (
	minZoneQuarterHours   = -48 // -12h
	maxZoneQuarterHours   = 56  // +14h
	quarterHourDur        = 15 * time.Minute
	clockZoneSnapTol      = 2 * time.Minute
	maxSlowCallCaptureLag = 5 * time.Minute
)

var fixedQuarterHourZones = func() [maxZoneQuarterHours - minZoneQuarterHours + 1]*time.Location {
	var out [maxZoneQuarterHours - minZoneQuarterHours + 1]*time.Location
	for qh := minZoneQuarterHours; qh <= maxZoneQuarterHours; qh++ {
		if qh == 0 {
			out[qh-minZoneQuarterHours] = time.UTC
		} else {
			out[qh-minZoneQuarterHours] = time.FixedZone("", qh*int(quarterHourDur/time.Second))
		}
	}
	return out
}()

func fixedQuarterHourZone(qh int) *time.Location {
	if qh < minZoneQuarterHours || qh > maxZoneQuarterHours {
		return time.UTC
	}
	return fixedQuarterHourZones[qh-minZoneQuarterHours]
}

// ClockZonePin stores the concurrency-safe per-test-set cross-zone naive
// timestamp offset pair (z1, z2) in quarter-hour UTC offsets (-48..+56, i.e.
// -12h..+14h, with z1 != z2). Same-zone naive datetimes (z1 == z2) always
// stay allowed without pinning or being blocked by a cross-zone pin; once the
// first non-expiry cross-zone naive datetime pins (z1, z2), any subsequent
// cross-zone naive datetime in the same test set must fit that pinned pair.
type ClockZonePin struct {
	mu     sync.RWMutex
	pinned bool
	z1     int16
	z2     int16
}

// NewClockZonePin returns an unpinned per-test-set ClockZonePin.
func NewClockZonePin() *ClockZonePin {
	return &ClockZonePin{}
}

// Pair returns the pinned quarter-hour UTC offset pair (z1, z2) and whether
// the pin has been established.
func (p *ClockZonePin) Pair() (z1, z2 int, pinned bool) {
	if p == nil {
		return 0, 0, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return int(p.z1), int(p.z2), p.pinned
}

// TryPin atomically pins a cross-zone pair (z1 != z2) if unpinned and returns
// true. Same-zone pairs (z1 == z2) are rejected and never pin. If already
// pinned, it returns true iff the existing pin equals (z1, z2).
func (p *ClockZonePin) TryPin(z1, z2 int) bool {
	if p == nil {
		return z1 != z2
	}
	if z1 == z2 || z1 < minZoneQuarterHours || z1 > maxZoneQuarterHours || z2 < minZoneQuarterHours || z2 > maxZoneQuarterHours {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.pinned {
		p.pinned = true
		p.z1 = int16(z1)
		p.z2 = int16(z2)
		return true
	}
	return int(p.z1) == z1 && int(p.z2) == z2
}

// Clone returns a scratch ClockZonePin initialized with p's current pinned
// state (or nil when p is nil) so speculative candidate evaluation cannot
// mutate the shared per-set pin.
func (p *ClockZonePin) Clone() *ClockZonePin {
	if p == nil {
		return nil
	}
	z1, z2, pinned := p.Pair()
	if !pinned {
		return &ClockZonePin{}
	}
	return &ClockZonePin{
		pinned: true,
		z1:     int16(z1),
		z2:     int16(z2),
	}
}

// CommitFrom copies any newly established cross-zone pin from other into p.
// Returns true when other is nil/unpinned or p accepts/matches other's pair,
// and false when p is already pinned to a different cross-zone pair.
func (p *ClockZonePin) CommitFrom(other *ClockZonePin) bool {
	if p == nil || other == nil {
		return true
	}
	z1, z2, pinned := other.Pair()
	if !pinned {
		return true
	}
	return p.TryPin(z1, z2)
}

// IsExpiryOrFutureClockFieldName reports whether fieldName's leaf identifier
// represents an expiry, deadline, TTL, or future-scheduled timestamp that must
// never establish or pin a cross-zone offset pair.
func IsExpiryOrFutureClockFieldName(fieldName string) bool {
	return isExpiryOrFutureClockFieldName(fieldName)
}

// isExpiryOrFutureClockFieldName reports whether fieldName's leaf identifier
// represents an expiry, deadline, TTL, or future-scheduled timestamp that must
// never establish or pin a cross-zone offset pair.
func isExpiryOrFutureClockFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	if norm, ok := normalizeOutsideClockFieldKey(leaf); ok {
		switch norm {
		case "exp", "ttl", "until", "validuntil", "notafter",
			"dueat", "duedate", "runat", "endat", "endsat",
			"startat", "startsat", "beginat", "beginsat",
			"expiresat", "expireat", "expiry", "deadline":
			return true
		}
		if strings.HasPrefix(norm, "expire") ||
			strings.HasPrefix(norm, "expiry") ||
			strings.HasPrefix(norm, "deadline") ||
			strings.HasPrefix(norm, "scheduled") ||
			strings.HasPrefix(norm, "nextrun") {
			return true
		}
	}
	words := splitIdentifierWords(leaf)
	for i, w := range words {
		switch {
		case w == "exp" || w == "ttl" || w == "until" || w == "deadline" || w == "deadlines":
			return true
		case strings.HasPrefix(w, "expire") || strings.HasPrefix(w, "expiry") || strings.HasPrefix(w, "schedul"):
			return true
		}
		if i+1 < len(words) {
			next := words[i+1]
			switch w {
			case "not":
				if next == "after" {
					return true
				}
			case "due":
				if next == "at" || next == "date" || next == "time" || next == "on" || next == "by" {
					return true
				}
			case "next":
				if next == "run" {
					return true
				}
			case "run", "end", "ends", "start", "starts", "begin", "begins":
				if next == "at" {
					return true
				}
			case "valid":
				if next == "until" || next == "to" || next == "thru" || next == "through" {
					return true
				}
			}
		}
	}
	return false
}

func nearestQuarterHourOffset(d, maxResidual time.Duration) (int, bool) {
	const (
		minDur = time.Duration(minZoneQuarterHours)*quarterHourDur - quarterHourDur/2
		maxDur = time.Duration(maxZoneQuarterHours)*quarterHourDur + quarterHourDur/2
	)
	if d < minDur || d > maxDur {
		return 0, false
	}
	var rounded int64
	if d >= 0 {
		rounded = int64((d + quarterHourDur/2) / quarterHourDur)
	} else {
		rounded = int64((d - quarterHourDur/2) / quarterHourDur)
	}
	if rounded < minZoneQuarterHours || rounded > maxZoneQuarterHours {
		return 0, false
	}
	residual := d - time.Duration(rounded)*quarterHourDur
	if residual < 0 {
		residual = -residual
	}
	if residual > maxResidual {
		return 0, false
	}
	return int(rounded), true
}

func isRealWorldQuarterHourOffset(qh int) bool {
	switch qh {
	case -48, -44, -40, -38, -36, -32, -28, -24, -20, -16, -14, -12, -10, -8, -4,
		0, 4, 8, 12, 14, 16, 18, 20, 22, 23, 24, 26, 28, 32, 35, 36, 38,
		40, 42, 44, 48, 51, 52, 55, 56:
		return true
	}
	return false
}

// isExactQuarterHourGridBucketOffClock reports whether both wall times sit
// squarely on a 15-minute (or hour) boundary (:00/:15/:30/:45 with 00s and
// 0ns) while at least one clock anchor is >10s away from that grid. Rounded
// grid buckets (e.g. bucket_start "15:00:00" vs "10:00:00" at 10:01Z) must
// never establish a cross-zone pin.
func isExactQuarterHourGridBucketOffClock(rWall, lWall, recAt, now time.Time) bool {
	if rWall.Nanosecond() != 0 || lWall.Nanosecond() != 0 ||
		rWall.Second() != 0 || lWall.Second() != 0 ||
		rWall.Minute()%15 != 0 || lWall.Minute()%15 != 0 {
		return false
	}
	offGrid := func(t time.Time) bool {
		u := t.UTC()
		rem := time.Duration(u.Minute()%15)*time.Minute +
			time.Duration(u.Second())*time.Second +
			time.Duration(u.Nanosecond())
		dist := rem
		if quarterHourDur-rem < dist {
			dist = quarterHourDur - rem
		}
		return dist > DefaultOffsetTolerance
	}
	return offGrid(recAt) || offGrid(now)
}

func appZoneOffsetUnchanged(loc *time.Location, recAt, liveAt time.Time) bool {
	if loc == nil {
		return true
	}
	_, recOff := recAt.In(loc).Zone()
	_, liveOff := liveAt.In(loc).Zone()
	return recOff == liveOff
}

func appZoneQuarterHourOffset(loc *time.Location, at time.Time) (int, bool) {
	if loc == nil {
		return 0, false
	}
	_, offSec := at.In(loc).Zone()
	if offSec%int(quarterHourDur/time.Second) != 0 {
		return 0, false
	}
	return offSec / int(quarterHourDur/time.Second), true
}

// isWindowOrFilterClockFieldName reports whether fieldName denotes a
// look-back/look-ahead window, filter boundary, expiry, or scheduled timestamp
// that may use an already-pinned ClockZonePin pair but must never create a new
// cross-zone pin.
func isWindowOrFilterClockFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	if isExpiryOrFutureClockFieldName(fieldName) {
		return true
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	for _, w := range words {
		switch w {
		case "since", "before", "after", "until", "from", "to",
			"start", "end", "min", "max", "gt", "gte", "gteq", "lt", "lte", "lteq",
			"cutoff", "deadline", "expire", "expires", "expiry",
			"remind", "due", "schedule", "window":
			return true
		}
	}
	return false
}

// isPositiveLookbackOrStartClockFieldName reports whether fieldName is a
// look-back or start timestamp (since, from, after, start*) that may match a
// positive real-world recorded offset against a live "now" value in the app's
// zone without setting the per-set ClockZonePin. End, to, until, before, and
// expiry/scheduled/limit fields always return false.
func isPositiveLookbackOrStartClockFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	words := splitIdentifierWords(leaf)
	allowed := false
	for i, w := range words {
		switch w {
		case "end", "ends", "to", "until", "before",
			"exp", "ttl", "deadline", "deadlines",
			"remind", "due", "min", "max",
			"gt", "gte", "gteq", "lt", "lte", "lteq",
			"cutoff", "window":
			return false
		}
		if strings.HasPrefix(w, "expire") ||
			strings.HasPrefix(w, "expiry") ||
			strings.HasPrefix(w, "schedul") {
			return false
		}
		if i+1 < len(words) {
			next := words[i+1]
			switch w {
			case "not":
				if next == "after" {
					return false
				}
			case "valid":
				if next == "until" || next == "to" || next == "thru" || next == "through" {
					return false
				}
			case "next":
				if next == "run" {
					return false
				}
			case "run":
				if next == "at" {
					return false
				}
			}
		}
		if w == "since" || w == "from" || w == "after" || strings.HasPrefix(w, "start") {
			allowed = true
		}
	}
	return allowed
}

// matchPositiveOffsetLookbackNowPair checks the narrow non-pinning exception
// for since/from/after/start* fields: a look-back timestamp cannot lie in the
// future of its own clock, so a positive real-world recorded offset paired with
// a live value at "now" in the app's zone (UTC when unknown) proves a real zone
// difference without setting the per-set ClockZonePin. Negative offsets (such
// as US-to-UTC) stay refused because they cannot be separated from a changed
// look-back window.
func matchPositiveOffsetLookbackNowPair(rWall, lWall, recAt, now time.Time, appZone *time.Location, fieldName string) (int, int, bool) {
	if !isPositiveLookbackOrStartClockFieldName(fieldName) {
		return 0, 0, false
	}
	if isExactQuarterHourGridBucketOffClock(rWall, lWall, recAt, now) {
		return 0, 0, false
	}
	liveLoc := appZone
	if liveLoc == nil {
		liveLoc = time.UTC
	}
	z2, ok2 := appZoneQuarterHourOffset(liveLoc, now)
	if !ok2 {
		return 0, 0, false
	}
	lIn := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), liveLoc)
	if !withinDuration(lIn.Sub(now), clockZoneSnapTol) {
		return 0, 0, false
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	if !ok1 || z1 <= 0 || z1 <= z2 || !isRealWorldQuarterHourOffset(z1) {
		return 0, 0, false
	}
	return z1, z2, true
}

// isNowClockFieldName reports whether fieldName denotes a current-event
// timestamp (such as created_at, updated_at, requestTime, orderTime,
// txnDateTime) rather than a look-back/look-ahead window or scheduled time,
// allowing two non-zero real-world IANA zones to pin when appZone is nil.
func isNowClockFieldName(fieldName string) bool {
	if fieldName == "" || isWindowOrFilterClockFieldName(fieldName) {
		return false
	}
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return false
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	if norm, ok := normalizeOutsideClockFieldKey(leaf); ok {
		switch norm {
		case "created", "createdat", "createdtime", "createdon", "createtime", "creationtime",
			"updated", "updatedat", "updatedtime", "updatedon", "updatetime",
			"modified", "modifiedat", "modifiedtime", "lastmodified", "lastmodifiedat",
			"lastseen", "lastseenat", "seenat",
			"heartbeat", "heartbeatat", "pingedat",
			"loggedat", "recordedat", "capturedat", "emittedat", "sentat", "receivedat",
			"checkedat", "syncedat", "lastsyncat", "lastsyncedat", "fetchedat", "polledat",
			"refreshedat", "processedat", "observedat", "auditedat", "lockedat",
			"finishedat", "completedat", "occurredat", "eventtime", "timestamp", "ts",
			"requesttime", "ordertime", "txndatetime":
			return true
		}
	}
	words := splitIdentifierWords(leaf)
	for i, w := range words {
		switch w {
		case "created", "updated", "modified", "heartbeat", "logged",
			"recorded", "observed", "synced", "checked", "sent", "received",
			"captured", "emitted", "audited", "locked", "finished", "completed",
			"occurred", "timestamp":
			return true
		case "last":
			if i+1 < len(words) && (words[i+1] == "seen" || words[i+1] == "sync" || words[i+1] == "synced" || words[i+1] == "modified") {
				return true
			}
		case "seen":
			if i+1 < len(words) && words[i+1] == "at" {
				return true
			}
		}
	}
	return false
}

func naiveClockZoneCandidateAllowedUnpinned(z1, z2 int, rWall, lWall, recAt, now time.Time, dstTol time.Duration, fieldName string, appZone *time.Location, pinReadOnly bool) bool {
	if appZoneOffsetUnchanged(appZone, recAt, now) && matchNaiveDSTTransitionWithTol(rWall, lWall, recAt, now, dstTol) {
		return true
	}
	if pinReadOnly || isWindowOrFilterClockFieldName(fieldName) {
		return false
	}
	if appZone != nil {
		appQH, ok := appZoneQuarterHourOffset(appZone, now)
		if !ok || z2 != appQH {
			return false
		}
		if z1 == 0 || z2 == 0 {
			return true
		}
		if fieldName != "" && isRealWorldQuarterHourOffset(z1) && isRealWorldQuarterHourOffset(z2) {
			rIn := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), fixedQuarterHourZone(z1))
			lIn := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), fixedQuarterHourZone(z2))
			if withinDuration(rIn.Sub(recAt), clockZoneSnapTol) && withinDuration(lIn.Sub(now), clockZoneSnapTol) {
				return true
			}
		}
		return false
	}
	if z1 == 0 || z2 == 0 {
		return true
	}
	if isRealWorldQuarterHourOffset(z1) && isRealWorldQuarterHourOffset(z2) && isNowClockFieldName(fieldName) {
		rIn := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), fixedQuarterHourZone(z1))
		lIn := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), fixedQuarterHourZone(z2))
		if withinDuration(rIn.Sub(recAt), clockZoneSnapTol) && withinDuration(lIn.Sub(now), clockZoneSnapTol) {
			return true
		}
	}
	return false
}

func matchParsedTimestampsInZonePair(recTime, liveTime time.Time, fmtKind tsFormat, recAt, now time.Time, tol time.Duration, fieldName string) bool {
	if (isMidnightTime(recTime) && isMidnightTime(liveTime)) ||
		((isMidnightTime(recTime) || isMidnightTime(liveTime)) && exceedsDuration(recTime.Sub(recAt), tol)) {
		if !isMidnightTime(recTime) || !isMidnightTime(liveTime) {
			return false
		}
		recDate := recTime.Format("2006-01-02")
		liveDate := liveTime.Format("2006-01-02")
		return recDate == recAt.In(recTime.Location()).Format("2006-01-02") &&
			liveDate == now.In(liveTime.Location()).Format("2006-01-02")
	}

	recOffset := recTime.Sub(recAt)
	liveOffset := liveTime.Sub(now)
	if exceedsDuration(recOffset, MaxRelativeTimeOffset) || exceedsDuration(liveOffset, MaxRelativeTimeOffset) {
		return false
	}
	if !withinDuration(recOffset, signDeadZone) || !withinDuration(liveOffset, signDeadZone) {
		if !sameOffsetSign(recOffset, liveOffset) {
			if recOffset >= 0 || liveOffset < 0 || liveOffset > signDeadZone {
				return false
			}
		}
	}
	if recOffset < 0 && recOffset >= -maxSlowCallCaptureLag {
		if liveOffset < recOffset-tol || liveOffset > tol {
			return false
		}
	} else {
		if exceedsDuration(liveOffset-recOffset, tol) {
			return false
		}
	}
	if fmtKind == tsFormatUnixMicro || fmtKind == tsFormatUnixNano {
		if exceedsDuration(recOffset, 5*time.Minute) || exceedsDuration(liveOffset, 5*time.Minute) {
			return false
		}
		unit := time.Microsecond
		if fmtKind == tsFormatUnixNano {
			unit = time.Nanosecond
		}
		if absDuration(liveTime.Sub(recTime)) <= unit && absDuration(now.Sub(recAt)) >= time.Millisecond {
			return false
		}
	}
	if isNumericEpochFormat(fmtKind) && withinDuration(now.Sub(recAt), time.Minute) && !isTimeFieldName(fieldName) {
		if exceedsDuration(recOffset, 5*time.Minute) || exceedsDuration(liveOffset, 5*time.Minute) {
			return false
		}
	}
	return true
}

func matchNaiveTimestampInZonePair(recVal, liveVal string, recAt, now time.Time, tol time.Duration, fieldName string, z1, z2 int) bool {
	rLoc := fixedQuarterHourZone(z1)
	lLoc := fixedQuarterHourZone(z2)
	recTime, recFmt := parseTimestamp(recVal, rLoc)
	liveTime, liveFmt := parseTimestamp(liveVal, lLoc)
	if recFmt == tsFormatNone || recFmt != liveFmt || hasExplicitDateTimeZone(recFmt) {
		return false
	}
	return matchParsedTimestampsInZonePair(recTime, liveTime, recFmt, recAt, now, tol, fieldName)
}

// matchNaiveTimestampWithZonePin evaluates a zone-less full datetime pair
// against the per-test-set cross-zone ClockZonePin. Same-zone naive pairs
// (z1 == z2) always stay allowed without pinning or being blocked by a
// cross-zone pin; when a cross-zone pair (pz1 != pz2) is pinned, any other
// cross-zone pair is refused.
func matchNaiveTimestampWithZonePin(recVal, liveVal string, recAt, now time.Time, origNowLoc, appZone *time.Location, tol time.Duration, fieldName string, pin *ClockZonePin, pinReadOnly bool) bool {
	rWall, rFmt := parseTimestamp(recVal, time.UTC)
	lWall, lFmt := parseTimestamp(liveVal, time.UTC)
	if rFmt == tsFormatNone || rFmt != lFmt || hasExplicitDateTimeZone(rFmt) {
		return false
	}

	blockNegativeUTCFallback := false
	if appZone != nil {
		recTime, rf := parseTimestamp(recVal, appZone)
		liveTime, lf := parseTimestamp(liveVal, appZone)
		if rf != tsFormatNone && rf == lf {
			if rf == tsFormatCompactDateTime {
				if matchParsedTimestamps(recTime, liveTime, rf, recAt, now, tol, fieldName) {
					return true
				}
			} else if matchParsedTimestampsInZonePair(recTime, liveTime, rf, recAt, now, tol, fieldName) {
				return true
			}
			if isExpiryOrFutureClockFieldName(fieldName) && recTime.Sub(recAt) > 0 && liveTime.Sub(now) > 0 {
				blockNegativeUTCFallback = true
			}
		}
	}

	// Same-zone on both sides (z1 == z2) always stays allowed and never pins.
	for _, loc := range candidateTimezonesWithOffsets(recAt.Location(), origNowLoc) {
		recTime, rf := parseTimestamp(recVal, loc)
		liveTime, lf := parseTimestamp(liveVal, loc)
		if rf == tsFormatNone || rf != lf {
			continue
		}
		if blockNegativeUTCFallback && (recTime.Sub(recAt) < -tol || liveTime.Sub(now) < -tol) {
			continue
		}
		if rf == tsFormatCompactDateTime {
			if matchParsedTimestamps(recTime, liveTime, rf, recAt, now, tol, fieldName) {
				return true
			}
			continue
		}
		if matchParsedTimestampsInZonePair(recTime, liveTime, rf, recAt, now, tol, fieldName) {
			return true
		}
	}

	if pin == nil {
		return matchNaiveDSTParsedTimestamp(recVal, liveVal, recAt, now, tol, fieldName)
	}

	// Cross-zone: if already pinned, ONLY the pinned (pz1, pz2) pair fits.
	if pz1, pz2, pinned := pin.Pair(); pinned {
		return matchNaiveTimestampInZonePair(recVal, liveVal, recAt, now, tol, fieldName, pz1, pz2)
	}

	// Unpinned cross-zone or DST transition: window/filter/expiry fields and
	// read-only pin callers (e.g. SQL WHERE predicates) never create a pin.
	// A positive real-world recorded offset paired with live "now" on
	// since/from/after/start* may still answer without pinning, and a real
	// IANA DST shift stays allowed without pinning.
	if pinReadOnly || isWindowOrFilterClockFieldName(fieldName) {
		if z1, z2, ok := matchPositiveOffsetLookbackNowPair(rWall, lWall, recAt, now, appZone, fieldName); ok &&
			matchNaiveTimestampInZonePair(recVal, liveVal, recAt, now, tol, fieldName, z1, z2) {
			return true
		}
		if appZoneOffsetUnchanged(appZone, recAt, now) {
			return matchNaiveDSTTransitionRelative(rWall, lWall, recAt, now, tol, fieldName)
		}
		return false
	}
	if isExactQuarterHourGridBucketOffClock(rWall, lWall, recAt, now) {
		return false
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if !ok1 || !ok2 || z1 == z2 {
		if appZoneOffsetUnchanged(appZone, recAt, now) {
			return matchNaiveDSTTransitionRelative(rWall, lWall, recAt, now, tol, fieldName)
		}
		return false
	}
	if !naiveClockZoneCandidateAllowedUnpinned(z1, z2, rWall, lWall, recAt, now, outsideClockTimeTolerance, fieldName, appZone, pinReadOnly) {
		return false
	}
	if !matchNaiveTimestampInZonePair(recVal, liveVal, recAt, now, tol, fieldName, z1, z2) {
		return false
	}
	if pin != nil && !pin.TryPin(z1, z2) {
		pz1, pz2, pinned := pin.Pair()
		return pinned && matchNaiveTimestampInZonePair(recVal, liveVal, recAt, now, tol, fieldName, pz1, pz2)
	}
	return true
}

// MatchNaivePinnedOrDSTClockDistance reports whether two naive (zoneless)
// full date-time strings rec and live sit at the same clock distance within
// strict symmetric tolerance tol under either an already-pinned cross-zone
// pair on pin or a real IANA DST transition. Explicit-zone timestamps return
// false, unpinned cross-zone shifts return false, and slow-call lag is never
// applied.
func MatchNaivePinnedOrDSTClockDistance(rec, live string, recAt, now time.Time, pin *ClockZonePin, tol time.Duration) bool {
	if rec == "" || live == "" || recAt.IsZero() || now.IsZero() || tol < 0 {
		return false
	}
	rTime, lTime, rFmt, lFmt, ok := parseCrossZoneFullDateTimePair(rec, live)
	if !ok || hasExplicitDateTimeZone(rFmt) || hasExplicitDateTimeZone(lFmt) {
		return false
	}
	rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
	lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
	if pz1, pz2, pinned := pin.Pair(); pinned {
		return matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now, pz1, pz2, tol)
	}
	return matchNaiveDSTTransitionWithTol(rWall, lWall, recAt, now, tol)
}

func matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now time.Time, z1, z2 int, tol time.Duration) bool {
	rLoc := fixedQuarterHourZone(z1)
	lLoc := fixedQuarterHourZone(z2)
	rIn := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), rLoc)
	lIn := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), lLoc)
	rOff := rIn.Sub(recAt)
	lOff := lIn.Sub(now)
	if !withinDuration(rOff, MaxRelativeTimeOffset) || !withinDuration(lOff, MaxRelativeTimeOffset) {
		return false
	}
	return withinDuration(lOff-rOff, tol)
}

func matchOutsideNaiveClockZoneUnpinned(rWall, lWall, recAt, now time.Time, fieldKey string, pin *ClockZonePin, appZone *time.Location, tol time.Duration, pinReadOnly bool) bool {
	if pinReadOnly || isWindowOrFilterClockFieldName(fieldKey) {
		if z1, z2, ok := matchPositiveOffsetLookbackNowPair(rWall, lWall, recAt, now, appZone, fieldKey); ok &&
			matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now, z1, z2, tol) {
			return true
		}
		if appZoneOffsetUnchanged(appZone, recAt, now) {
			return matchNaiveDSTTransitionRelative(rWall, lWall, recAt, now, tol, fieldKey)
		}
		return false
	}
	if isExactQuarterHourGridBucketOffClock(rWall, lWall, recAt, now) {
		return false
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if !ok1 || !ok2 || z1 == z2 {
		if appZoneOffsetUnchanged(appZone, recAt, now) {
			return matchNaiveDSTTransitionRelative(rWall, lWall, recAt, now, tol, fieldKey)
		}
		return false
	}
	if !naiveClockZoneCandidateAllowedUnpinned(z1, z2, rWall, lWall, recAt, now, tol, fieldKey, appZone, pinReadOnly) {
		return false
	}
	if !matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now, z1, z2, tol) {
		return false
	}
	if pin != nil && !pin.TryPin(z1, z2) {
		pz1, pz2, pinned := pin.Pair()
		return pinned && matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now, pz1, pz2, tol)
	}
	return true
}

// TryPreScanNaiveClockZonePin inspects a single non-expiry naive datetime pair
// to see whether it establishes a cross-zone offset pair on opts.ClockZonePin
// before multi-field judging runs. It never vetoes and returns true iff the
// pin is now established.
func TryPreScanNaiveClockZonePin(recorded string, recordedAt time.Time, live string, now time.Time, opts Options) bool {
	if opts.ClockZonePin == nil || opts.ClockZonePinReadOnly || recorded == "" || live == "" || recorded == live || recordedAt.IsZero() {
		return false
	}
	if isWindowOrFilterClockFieldName(opts.FieldName) {
		return false
	}
	if _, _, pinned := opts.ClockZonePin.Pair(); pinned {
		return true
	}
	if len(recorded) > maxCrossZoneEmbeddedSpan || len(live) > maxCrossZoneEmbeddedSpan {
		return false
	}
	if opts.FieldName != "" && isOutsideClockFieldPairNoised(opts, opts.FieldName, leafFieldName(opts.FieldName), recorded, live) {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	rNorm := unescapeOutsideClockPercent(recorded)
	lNorm := unescapeOutsideClockPercent(live)
	if rNorm == lNorm {
		return false
	}
	return tryPreScanOutsideNaiveClockZonePin(rNorm, lNorm, recordedAt, now, opts.FieldName, opts.ClockZonePin, opts.AppZone, opts.ClockZonePinReadOnly)
}

func tryPreScanOutsideNaiveClockZonePin(rNorm, lNorm string, recordedAt, now time.Time, fieldKey string, pin *ClockZonePin, appZone *time.Location, pinReadOnly bool) bool {
	if pin == nil || pinReadOnly || isWindowOrFilterClockFieldName(fieldKey) || rNorm == "" || lNorm == "" || rNorm == lNorm ||
		len(rNorm) > maxCrossZoneEmbeddedSpan || len(lNorm) > maxCrossZoneEmbeddedSpan {
		return false
	}
	if _, _, pinned := pin.Pair(); pinned {
		return true
	}
	rTime, lTime, rFmt, lFmt, ok := parseCrossZoneFullDateTimePair(rNorm, lNorm)
	if !ok || hasExplicitDateTimeZone(rFmt) || hasExplicitDateTimeZone(lFmt) {
		return false
	}
	rWall := time.Date(rTime.Year(), rTime.Month(), rTime.Day(), rTime.Hour(), rTime.Minute(), rTime.Second(), rTime.Nanosecond(), time.UTC)
	lWall := time.Date(lTime.Year(), lTime.Month(), lTime.Day(), lTime.Hour(), lTime.Minute(), lTime.Second(), lTime.Nanosecond(), time.UTC)
	if matchOutsideWallGrid(rWall, lWall, recordedAt, now) {
		return false
	}
	if appZone != nil {
		rIn := time.Date(rWall.Year(), rWall.Month(), rWall.Day(), rWall.Hour(), rWall.Minute(), rWall.Second(), rWall.Nanosecond(), appZone)
		lIn := time.Date(lWall.Year(), lWall.Month(), lWall.Day(), lWall.Hour(), lWall.Minute(), lWall.Second(), lWall.Nanosecond(), appZone)
		rOff := rIn.Sub(recordedAt)
		lOff := lIn.Sub(now)
		if withinDuration(rOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff-rOff, outsideClockTimeTolerance) {
			return false
		}
	}
	if forEachCrossZoneClockPair(recordedAt, now, func(recT, liveT time.Time) bool {
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), recT.Hour(), recT.Minute(), recT.Second(), recT.Nanosecond(), time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), liveT.Hour(), liveT.Minute(), liveT.Second(), liveT.Nanosecond(), time.UTC)
		rOff := rWall.Sub(rClock)
		lOff := lWall.Sub(lClock)
		return withinDuration(rOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff, MaxRelativeTimeOffset) &&
			withinDuration(lOff-rOff, outsideClockTimeTolerance)
	}) {
		return false
	}
	if matchOutsideNaiveClockZoneUnpinned(rWall, lWall, recordedAt, now, fieldKey, pin, appZone, outsideClockTimeTolerance, pinReadOnly) {
		_, _, pinned := pin.Pair()
		return pinned
	}
	return false
}
