package replay

import (
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type inFlightBgEntry struct {
	name    string
	ownerTC string
	prevTC  string
	reqAt   time.Time
	resAt   time.Time
}

// inFlightBgPlan tracks background recordings that started in a gap outside
// every recorded test window and ended inside or after a later test window.
// Each such recording stays visible to:
//   - its overlapped test(s) first (the primary overlapped test already owns
//     it via InFlightInto; any additional spanned tests receive it ahead of
//     their own post-test candidates),
//   - the worker pool between tests (earliest request time first once its
//     preceding test has begun), and
//   - the test it started after (as a concurrent candidate, after that test's
//     own and overlapped recordings, earliest request time first).
//
// Each recording answers at most once across the entire staging via
// exactClaims, and never counts as an overlapped test's own unmatched or
// missing call. Queue deliveries, answer-placed long-polls, and carry-over
// recordings are excluded and keep their existing ownership unchanged.
type inFlightBgPlan struct {
	bgNames          map[string]bool
	ordered          []inFlightBgEntry
	cands            map[string][]string
	groups           map[string]map[string]bool
	byOwner          map[string][]string
	msgDeliveryTests map[string]bool
}

// trailingGapEligible reports whether a test's own recording may remain
// answerable in the gap immediately after that test's response until the next
// test opens. Beyond per-test InFlightEligible recordings, this includes
// test-owned session-lifetime recordings (such as Generic exchanges or pre-tag
// untagged HTTP/MySQL recordings) that are not protocol-phase, window-bound,
// carry-over, answer-placed, or async.
func trailingGapEligible(mk *models.Mock) bool {
	if models.InFlightEligible(mk) {
		return true
	}
	if mk == nil || mk.OutsideTestScopes() || mk.IsAsync() || models.WindowBound(mk.Kind) || models.IsCarryOver(mk) || models.IsAnswerPlaced(mk) {
		return false
	}
	lt := mk.TestModeInfo.Lifetime
	if !mk.TestModeInfo.LifetimeDerived {
		cp := *mk
		cp.DeriveLifetime()
		lt = cp.TestModeInfo.Lifetime
	}
	return lt == models.LifetimeSession
}

func (r *Replayer) planInFlightBackgroundCandidates(
	testCases []*models.TestCase,
	servingMappings map[string][]models.MockEntry,
	stored ...[]*models.Mock,
) {
	if r == nil || r.exact == nil || !r.agentServesConcurrent() || len(testCases) == 0 {
		return
	}
	storedByName := make(map[string]*models.Mock)
	for _, list := range stored {
		for _, mk := range list {
			if mk != nil && mk.Name != "" {
				if _, seen := storedByName[mk.Name]; !seen {
					storedByName[mk.Name] = mk
				}
			}
		}
	}
	if len(storedByName) == 0 {
		return
	}

	// Track each test's eligible non-delivery, non-answer-placed, non-carry-over
	// owned recordings so any recording left unused when the test ends stays
	// answerable in the gap until the next test opens (each recording once via
	// exactClaims).
	owners := make([]string, 0, len(r.exact.owned))
	for tc := range r.exact.owned {
		owners = append(owners, tc)
	}
	sort.Strings(owners)
	trailing := make(map[string][]string, len(owners))
	var msgDeliveryTests map[string]bool
	for _, tc := range owners {
		var elig []string
		for _, name := range r.exact.owned[tc] {
			if name == "" {
				continue
			}
			mk := storedByName[name]
			if models.IsMessageDelivery(mk) {
				if msgDeliveryTests == nil {
					msgDeliveryTests = make(map[string]bool)
				}
				msgDeliveryTests[tc] = true
				continue
			}
			if r.exact.isWorker(name) || r.exact.answerPlaced[name] {
				continue
			}
			if !trailingGapEligible(mk) {
				continue
			}
			elig = append(elig, name)
		}
		if len(elig) > 0 {
			trailing[tc] = elig
		}
	}
	if len(trailing) > 0 {
		r.exact.trailingEligible = trailing
	}

	type tcWin struct {
		name  string
		idx   int
		start time.Time
		end   time.Time
	}
	wins := make([]models.TestWindow, 0, len(testCases))
	tcWins := make([]tcWin, 0, len(testCases))
	winByTC := make(map[string]tcWin, len(testCases))
	for i, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		tw := tcWin{name: tc.Name, idx: i, start: w.Start, end: w.End}
		tcWins = append(tcWins, tw)
		winByTC[tc.Name] = tw
		wins = append(wins, w)
	}
	if len(tcWins) == 0 {
		if len(msgDeliveryTests) > 0 {
			r.exact.inFlightBg = &inFlightBgPlan{msgDeliveryTests: msgDeliveryTests}
		}
		return
	}
	sched := models.NewWindowSchedule(wins)

	var entries []inFlightBgEntry
	bgNames := make(map[string]bool)
	groups := make(map[string]map[string]bool)
	byOwner := make(map[string][]string)
	overlappedCands := make(map[string][]inFlightBgEntry)
	prevCands := make(map[string][]inFlightBgEntry)
	poolSet := make(map[string]bool, len(r.exact.pool))
	for _, n := range r.exact.pool {
		poolSet[n] = true
	}

	for _, ownerTC := range owners {
		ownerWin, ok := winByTC[ownerTC]
		if !ok {
			continue
		}
		for _, name := range r.exact.owned[ownerTC] {
			if name == "" || bgNames[name] || r.exact.isWorker(name) || r.exact.answerPlaced[name] {
				continue
			}
			mk := storedByName[name]
			if !models.InFlightEligible(mk) || models.IsMessageDelivery(mk) {
				continue
			}
			reqAt := mk.Spec.ReqTimestampMock
			resAt := mk.Spec.ResTimestampMock
			if reqAt.IsZero() || resAt.IsZero() {
				continue
			}
			// Must start strictly before the overlapped test began and finish
			// at or after its start, while starting outside every recorded
			// test window.
			if !reqAt.Before(ownerWin.start) || resAt.Before(ownerWin.start) {
				continue
			}
			if sched.Contains(reqAt) {
				continue
			}
			// Find the test it started after (latest End before reqAt; ties
			// broken by latest Start, then latest test index). Calls starting
			// before the first test have prev == nil (app start-up calls still
			// running when test 1 opened) and are staged into the startup pool
			// while also staying visible to the overlapped test(s) via
			// exactClaims (answered at most once).
			var prev *tcWin
			for i := range tcWins {
				w := &tcWins[i]
				if !w.end.Before(reqAt) {
					continue
				}
				if prev == nil ||
					w.end.After(prev.end) ||
					(w.end.Equal(prev.end) && (w.start.After(prev.start) || (w.start.Equal(prev.start) && w.idx > prev.idx))) {
					prev = w
				}
			}
			if prev != nil && prev.name == ownerTC {
				continue
			}

			prevName := ""
			if prev != nil {
				prevName = prev.name
			} else if !poolSet[name] {
				poolSet[name] = true
				r.exact.pool = append(r.exact.pool, name)
			}
			ent := inFlightBgEntry{
				name:    name,
				ownerTC: ownerTC,
				prevTC:  prevName,
				reqAt:   reqAt,
				resAt:   resAt,
			}
			bgNames[name] = true
			entries = append(entries, ent)
			byOwner[ownerTC] = append(byOwner[ownerTC], name)
			grp := map[string]bool{
				ownerTC: true,
			}
			if prevName != "" {
				grp[prevName] = true
				prevCands[prevName] = append(prevCands[prevName], ent)
			}
			// Any additional test whose window also started while this
			// background call was still in flight sees it as an overlapped
			// candidate ahead of its own post-test candidates.
			for i := range tcWins {
				w := &tcWins[i]
				if w.name == ownerTC || w.name == prevName {
					continue
				}
				if !w.start.Before(ownerWin.start) && !w.start.After(resAt) {
					overlappedCands[w.name] = append(overlappedCands[w.name], ent)
					grp[w.name] = true
				}
			}
			groups[name] = grp
		}
	}
	if len(entries) == 0 {
		if len(msgDeliveryTests) > 0 {
			r.exact.inFlightBg = &inFlightBgPlan{msgDeliveryTests: msgDeliveryTests}
		}
		return
	}

	sortEntries := func(list []inFlightBgEntry) {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].reqAt.Equal(list[j].reqAt) {
				return list[i].reqAt.Before(list[j].reqAt)
			}
			return list[i].name < list[j].name
		})
	}
	sortEntries(entries)

	tcSet := make(map[string]struct{}, len(overlappedCands)+len(prevCands))
	for tc := range overlappedCands {
		tcSet[tc] = struct{}{}
	}
	for tc := range prevCands {
		tcSet[tc] = struct{}{}
	}
	cands := make(map[string][]string, len(tcSet))
	for tc := range tcSet {
		ov := overlappedCands[tc]
		pr := prevCands[tc]
		sortEntries(ov)
		sortEntries(pr)
		seen := make(map[string]bool, len(ov)+len(pr))
		out := make([]string, 0, len(ov)+len(pr))
		for _, e := range ov {
			if !seen[e.name] {
				seen[e.name] = true
				out = append(out, e.name)
			}
		}
		for _, e := range pr {
			if !seen[e.name] {
				seen[e.name] = true
				out = append(out, e.name)
			}
		}
		if len(out) > 0 {
			cands[tc] = out
		}
	}

	r.exact.inFlightBg = &inFlightBgPlan{
		bgNames:          bgNames,
		ordered:          entries,
		cands:            cands,
		groups:           groups,
		byOwner:          byOwner,
		msgDeliveryTests: msgDeliveryTests,
	}
}

func (p *exactPlan) isInFlightBackground(name string) bool {
	return p != nil && p.inFlightBg != nil && name != "" && p.inFlightBg.bgNames[name]
}

func (p *exactPlan) inFlightBackgroundCandidatesFor(test string) []string {
	if p == nil || p.inFlightBg == nil || test == "" {
		return nil
	}
	return p.inFlightBg.cands[test]
}

func (p *exactPlan) inFlightBgNamesFor(test string) []string {
	if p == nil || p.inFlightBg == nil || test == "" {
		return nil
	}
	return p.inFlightBg.byOwner[test]
}

func (p *exactPlan) hasMessageDelivery(test string) bool {
	return p != nil && p.inFlightBg != nil && test != "" && p.inFlightBg.msgDeliveryTests[test]
}

// startupInFlightAhead returns in-flight startup recordings (started before
// the first test, ended inside or after a test) so Stage can offer them via
// exactClaims before test 1 opens.
func (p *exactPlan) startupInFlightAhead() []string {
	if p == nil || p.inFlightBg == nil || len(p.inFlightBg.ordered) == 0 {
		return nil
	}
	var out []string
	for _, e := range p.inFlightBg.ordered {
		if e.prevTC == "" {
			out = append(out, e.name)
		}
	}
	return out
}

// poolAheadFor returns the ahead recording names for the pool view before next.
// When in-flight background recordings are planned, any such recording whose
// preceding test has already begun (or that started at app startup, or whose
// primary overlapped test is next) is included in earliest-request-time order
// alongside next's own ahead recordings so calls crossing a test boundary into
// the worker pool are served once and never dropped as tail contamination.
// Ended-test trailing recordings are returned separately by poolTrailingFor so
// parsers never mix them into ahead.
func (p *exactPlan) poolAheadFor(next string) []string {
	if p == nil {
		return nil
	}
	base := p.ahead[next]
	hasBg := p.inFlightBg != nil && len(p.inFlightBg.ordered) > 0
	if !hasBg {
		return append([]string(nil), base...)
	}
	capHint := len(base) + len(p.inFlightBg.ordered)
	out := make([]string, 0, capHint)
	seen := make(map[string]bool, capHint)
	for _, n := range base {
		if n == "" || seen[n] || p.inFlightBg.bgNames[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, e := range p.inFlightBg.ordered {
		if seen[e.name] {
			continue
		}
		if e.prevTC == "" || e.ownerTC == next || p.begun[e.prevTC] {
			seen[e.name] = true
			out = append(out, e.name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// poolTrailingFor returns the ended test's eligible trailing recording names
// for the pool view before next, excluding any name already carried in
// poolAheadFor(next). Kept strictly separate from Ahead so parsers can offer
// trailing recordings only on exact equality including marked fields.
func (p *exactPlan) poolTrailingFor(next string) []string {
	if p == nil || p.lastEndedTest == "" || len(p.trailingEligible) == 0 {
		return nil
	}
	trailing := p.trailingEligible[p.lastEndedTest]
	if len(trailing) == 0 {
		return nil
	}
	var aheadSet map[string]bool
	if ahead := p.poolAheadFor(next); len(ahead) > 0 {
		aheadSet = make(map[string]bool, len(ahead))
		for _, n := range ahead {
			aheadSet[n] = true
		}
	}
	out := make([]string, 0, len(trailing))
	seen := make(map[string]bool, len(trailing))
	for _, n := range trailing {
		if n == "" || seen[n] || aheadSet[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
