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

// ClockZonePin stores the concurrency-safe per-test-set naive-timestamp zone
// pair (z1, z2) in quarter-hour UTC offsets (-48..+56, i.e. -12h..+14h).
// Once the first non-expiry current-time naive datetime pins (z1, z2) --
// including (0, 0) when UTC->UTC matches first -- every subsequent naive
// datetime in the same test set must fit that pinned pair.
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

// TryPin atomically pins (z1, z2) if unpinned and returns true. If already
// pinned, it returns true iff the existing pin equals (z1, z2).
func (p *ClockZonePin) TryPin(z1, z2 int) bool {
	if p == nil {
		return true
	}
	if z1 < minZoneQuarterHours || z1 > maxZoneQuarterHours || z2 < minZoneQuarterHours || z2 > maxZoneQuarterHours {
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
			case "run", "end", "ends":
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

func naiveClockZoneCandidateAllowedUnpinned(z1, z2 int, rWall, lWall, recAt, now time.Time, dstTol time.Duration) bool {
	if z1 == 0 || z2 == 0 {
		return true
	}
	return matchNaiveDSTTransitionWithTol(rWall, lWall, recAt, now, dstTol)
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

func maybePinSameZoneNaiveTimestamp(rWall, lWall, recAt, now time.Time, fieldName string, pin *ClockZonePin) {
	if pin == nil || isExpiryOrFutureClockFieldName(fieldName) {
		return
	}
	if _, _, pinned := pin.Pair(); pinned {
		return
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if ok1 && ok2 && z1 == z2 {
		pin.TryPin(z1, z2)
	}
}

// matchNaiveTimestampWithZonePin evaluates a zone-less full datetime pair
// against the per-test-set ClockZonePin (or stateless Guard A/B when pin is
// nil). When pin is already pinned, ONLY the pinned (z1, z2) pair is accepted.
func matchNaiveTimestampWithZonePin(recVal, liveVal string, recAt, now time.Time, origNowLoc *time.Location, tol time.Duration, fieldName string, pin *ClockZonePin) bool {
	rWall, rFmt := parseTimestamp(recVal, time.UTC)
	lWall, lFmt := parseTimestamp(liveVal, time.UTC)
	if rFmt == tsFormatNone || rFmt != lFmt || hasExplicitDateTimeZone(rFmt) {
		return false
	}

	if pz1, pz2, pinned := pin.Pair(); pinned {
		return matchNaiveTimestampInZonePair(recVal, liveVal, recAt, now, tol, fieldName, pz1, pz2)
	}

	// Unpinned: try consistent single fixed-offset / local timezone first.
	for _, loc := range candidateTimezonesWithOffsets(recAt.Location(), origNowLoc) {
		recTime, rf := parseTimestamp(recVal, loc)
		liveTime, lf := parseTimestamp(liveVal, loc)
		if rf == tsFormatNone || rf != lf {
			continue
		}
		if matchParsedTimestampsInZonePair(recTime, liveTime, rf, recAt, now, tol, fieldName) {
			maybePinSameZoneNaiveTimestamp(rWall, lWall, recAt, now, fieldName, pin)
			return true
		}
	}

	// Unpinned cross-zone or DST transition: expiry/future fields never pin.
	if isExpiryOrFutureClockFieldName(fieldName) {
		return false
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if !ok1 || !ok2 {
		return false
	}
	if !naiveClockZoneCandidateAllowedUnpinned(z1, z2, rWall, lWall, recAt, now, outsideClockTimeTolerance) {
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

func matchOutsideNaiveClockZoneUnpinned(rWall, lWall, recAt, now time.Time, fieldKey string, pin *ClockZonePin, tol time.Duration) bool {
	if isExpiryOrFutureClockFieldName(fieldKey) {
		return false
	}
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if !ok1 || !ok2 {
		return false
	}
	if !naiveClockZoneCandidateAllowedUnpinned(z1, z2, rWall, lWall, recAt, now, tol) {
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

func matchNaiveClockZoneStateless(rWall, lWall, recAt, now time.Time, tol time.Duration) bool {
	z1, ok1 := nearestQuarterHourOffset(rWall.Sub(wallUTCClockWithNano(recAt.UTC())), clockZoneSnapTol)
	z2, ok2 := nearestQuarterHourOffset(lWall.Sub(wallUTCClockWithNano(now.UTC())), clockZoneSnapTol)
	if !ok1 || !ok2 {
		return false
	}
	if !naiveClockZoneCandidateAllowedUnpinned(z1, z2, rWall, lWall, recAt, now, tol) {
		return false
	}
	return matchOutsideNaiveClockZonePinned(rWall, lWall, recAt, now, z1, z2, tol)
}
