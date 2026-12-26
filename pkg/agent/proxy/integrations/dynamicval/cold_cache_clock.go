package dynamicval

import (
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func init() {
	models.RegisterColdCacheClockEqual(MatchColdCacheClockValue)
}

// MatchColdCacheClockValue reports whether two differing scalar values in
// recorded answers move with the clock between askedAt and ownAt under the
// shared MatchTimestamp rule. Both anchors must be non-zero, and the check is
// applied symmetrically so order between the two recordings never changes the
// result and distinct historical timestamps stay rejected.
func MatchColdCacheClockValue(fieldName, askedVal string, askedAt time.Time, ownVal string, ownAt time.Time) bool {
	if askedVal == "" || ownVal == "" || askedVal == ownVal || askedAt.IsZero() || ownAt.IsZero() {
		return false
	}
	if !MatchTimestamp(askedVal, ownVal, Options{
		FieldName:  fieldName,
		RecordedAt: askedAt,
		Now:        ownAt,
	}) {
		return false
	}
	return MatchTimestamp(ownVal, askedVal, Options{
		FieldName:  fieldName,
		RecordedAt: ownAt,
		Now:        askedAt,
	})
}
