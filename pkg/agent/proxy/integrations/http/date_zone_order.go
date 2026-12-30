package http

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

var httpDateZoneRankCalls atomic.Int64

// HTTPDateZoneRankCallsForTest returns the cumulative number of
// httpMockDateZoneRank evaluations performed on dated requests.
func HTTPDateZoneRankCallsForTest() int64 {
	return httpDateZoneRankCalls.Load()
}

// ResetHTTPDateZoneRankCallsForTest resets the httpMockDateZoneRank counter.
func ResetHTTPDateZoneRankCallsForTest() {
	httpDateZoneRankCalls.Store(0)
}

// httpMockDateZoneRank returns the worst (max) dynamicval.ClockDateZoneRank
// across all unmasked differing fields (including path segments) between input
// and m: 0 = known zone / non-date, 1 = other offset only (e.g. phantom
// UTC+13:45 or unlearned +05:30 across midnight), 2 = dates do not stand at
// the same distance in any zone. Returns 0 immediately when input carries no
// clock date/time hint.
func (h *HTTP) httpMockDateZoneRank(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	now time.Time,
) uint8 {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || !requestHasClockDateOrTime(input) {
		return dynamicval.DateZoneRankKnownZone
	}
	httpDateZoneRankCalls.Add(1)
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	if opts.Now.IsZero() {
		opts.Now = now
	}
	if opts.Now.IsZero() {
		opts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	opts.AppZone = httpAppZoneOf(ctx)
	diffs := strictDiff(ctx, input, live, m, n)
	if len(diffs) == 0 {
		return dynamicval.DateZoneRankKnownZone
	}
	var worst uint8
	checkPair := func(recVal, liveVal string) {
		if recVal == liveVal {
			return
		}
		r := dynamicval.ClockDateZoneRank(recVal, liveVal, opts)
		if r > worst {
			worst = r
		}
	}
	for _, f := range diffs {
		p := strings.ToLower(strings.TrimSpace(f.diff.Path))
		if p == "path" || strings.HasPrefix(p, "path.") || strings.HasPrefix(p, "url.path") {
			if input.url != nil {
				if recPath, ok := recordedURLPath(m.Spec.HTTPReq.URL); ok {
					rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
					lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
					if len(rSegs) == len(lSegs) {
						for i := range rSegs {
							checkPair(rSegs[i], lSegs[i])
							if worst == dynamicval.DateZoneRankMismatch {
								return worst
							}
						}
						continue
					}
				}
			}
		}
		recVal := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		liveVal := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		checkPair(recVal, liveVal)
		if worst == dynamicval.DateZoneRankMismatch {
			return worst
		}
	}
	return worst
}

func httpOutsideWriteDiffsWithDateRank(diffs []integrations.OutsideWriteDiff, rank uint8) []integrations.OutsideWriteDiff {
	if rank == integrations.OutsideDateZoneKnown {
		return diffs
	}
	if len(diffs) == 0 {
		return []integrations.OutsideWriteDiff{{DateZoneRank: rank}}
	}
	out := make([]integrations.OutsideWriteDiff, len(diffs))
	copy(out, diffs)
	for i := range out {
		if rank > out[i].DateZoneRank {
			out[i].DateZoneRank = rank
		}
	}
	return out
}

// stableOrderMocksByDateZoneRank orders candidates with lowest ClockDateZoneRank
// (0 = known zone, 1 = other offset, 2 = mismatch) first while preserving
// recorded order within each rank and refusing nothing.
func (h *HTTP) stableOrderMocksByDateZoneRank(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	n strictNoise,
	cands []*models.Mock,
	now time.Time,
) []*models.Mock {
	if len(cands) <= 1 || !requestHasClockDateOrTime(input) {
		return cands
	}
	ranks := make([]uint8, len(cands))
	first := h.httpMockDateZoneRank(ctx, mockDb, input, live, cands[0], n, now)
	ranks[0] = first
	allSame := true
	for i := 1; i < len(cands); i++ {
		r := h.httpMockDateZoneRank(ctx, mockDb, input, live, cands[i], n, now)
		ranks[i] = r
		if r != first {
			allSame = false
		}
	}
	if allSame {
		return cands
	}
	out := make([]*models.Mock, 0, len(cands))
	for want := uint8(0); want <= dynamicval.DateZoneRankMismatch; want++ {
		for i, m := range cands {
			if ranks[i] == want {
				out = append(out, m)
			}
		}
	}
	return out
}

func preferKnownZoneClockCandidates(cands []dynamicMatchCandidate) []dynamicMatchCandidate {
	if len(cands) <= 1 {
		return cands
	}
	var exact []dynamicMatchCandidate
	for _, c := range cands {
		if !c.hasTimeDiff || c.allTimeDiffsExactTZ {
			exact = append(exact, c)
		}
	}
	if len(exact) > 0 && len(exact) < len(cands) {
		return exact
	}
	return cands
}
