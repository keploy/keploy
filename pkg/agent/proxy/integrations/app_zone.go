package integrations

import (
	"context"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
)

// AppZoneOf returns the application process time zone attached to ctx via
// learn.WithProcZone, or nil when ctx is nil or carries no known process zone.
// Parsers populate dynamicval.Options.AppZone from this helper so calendar-day
// ordering evaluates dates in the application's own zone instead of the
// agent's host zone.
func AppZoneOf(ctx context.Context) *time.Location {
	if ctx == nil {
		return nil
	}
	return learn.ProcZoneOf(ctx).Loc
}
