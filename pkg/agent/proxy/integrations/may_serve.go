package integrations

import (
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// MayServeConfig configures MayServe, the single final Rule 5 decision gate
// before serving or confirming any non-byte-equal candidate.
type MayServeConfig struct {
	// DB is the live per-call MockMemDb (pass heldScope / roundScope directly;
	// never unwrap to root or strip CurrentTestWindow / WindowSnapshot /
	// RecordedSetRanger / OwnedLister / InboundOrigin).
	DB MockMemDb
	// Kind is the protocol models.Kind used for cached whole-shape summaries on
	// RecordedSetRanger stores.
	Kind models.Kind
	// ShapeMocks is an optional in-memory shape pool for minimal/non-ranger
	// stores (leave nil on RecordedSetRanger stores).
	ShapeMocks []*models.Mock
	// Extract returns the canonical clear-text (field, value) entries for a
	// recorded mock in the same field-name space as liveEntries.
	Extract func(*models.Mock) []ClearIDEntry
	// IsUserNoisePlace optionally reports whether field is explicitly marked as
	// user-configured noise (keploy.yml, noise.req in the recording, or
	// per-test noise). Never pass Mock.Noise or auto-learned Spec.ReqBodyNoise
	// marks here.
	IsUserNoisePlace func(field string) bool
	// ShapeKey optionally overrides the default whole-shape bucket key used for
	// Step 2 open-test and pause statistics when a protocol's command shape is
	// not captured by maskedFallbackShapeKeyOf (for example, ZooKeeper dynamic
	// znode paths or custom wire templates). Leave nil to use the default
	// protocol shape key.
	ShapeKey func(*models.Mock) string
	// BareReceiptWrite marks whether candidate is a bare-receipt write in a
	// parser that uses dynamicval's repeat-value app-made-per-start rule
	// (e.g. multi-pod heartbeats where every distinct recorded app-made ID
	// repeats across recordings with zero singletons). Leave false for reads
	// and data-bearing answers.
	BareReceiptWrite bool
}

type mayServeDiff struct {
	field      string
	recVal     string
	liveVal    string
	extraCands []string
}

// MayServe is the single final Rule 5 choke-point before serving or confirming
// any non-byte-equal candidate. Doors only propose candidates; MayServe
// decides.
//
// MayServe is strictly read-only and never consumes candidate. When MayServe
// returns false, the caller must continue to the next candidate without
// consuming candidate, and refuse the call only when no candidate remains.
//
// Semantics:
//   - Before the first test (app start): returns true (never refuses).
//   - Byte-equal entries across all fields: returns true immediately without
//     constructing a lookup.
//   - Always binds liveEntries via SetLiveEntries so Step 2 list and scalar
//     rules apply uniformly across every door and verdict.
//   - Asks the existing LearnedMarkRule5Lookup.RefusesField rule for every
//     differing (field, recVal, liveVal) pair, regardless of whether the
//     proposing door saw VerdictUnclear, VerdictAppMinted, a learned mark, a
//     masked sibling, a list, a path segment, a quick cursor, or a batch.
//   - Exempts only explicit user noise (IsUserNoisePlace), delivered/derived
//     PII fakes (DeliveredPIIMaskedFakes), and per-field PII/redaction-masked
//     places (never Mock.Noise learned marks and never whole-mock skips when a
//     sibling field is masked).
func MayServe(cfg MayServeConfig, candidate *models.Mock, liveEntries []ClearIDEntry) bool {
	if candidate == nil || cfg.Extract == nil || len(liveEntries) == 0 {
		return true
	}
	if cfg.DB != nil && IsOutsideTest(cfg.DB) && safeBeforeFirstTest(cfg.DB) {
		return true
	}
	candEntries := cfg.Extract(candidate)
	diffs := diffClearIDEntriesForMayServe(candEntries, liveEntries)
	if len(diffs) == 0 {
		return true
	}
	r5 := NewLearnedMarkRule5Lookup(
		cfg.DB,
		cfg.Kind,
		cfg.ShapeMocks,
		cfg.Extract,
		DeliveredPIIMaskedFakes(cfg.DB),
		cfg.IsUserNoisePlace,
	)
	if cfg.ShapeKey != nil {
		r5.SetShapeKey(cfg.ShapeKey)
	}
	if cfg.BareReceiptWrite {
		r5.SetBareReceiptWrite(true)
	}
	r5.entriesByMock = map[*models.Mock][]ClearIDEntry{candidate: candEntries}
	return r5.mayServeWithDiffs(candidate, liveEntries, diffs)
}

// MayServe reports whether candidate may be served for a non-byte-equal live
// call with liveEntries, reusing this lookup's cached whole-shape and
// open-own-shape summaries across multiple proposed candidates for one call.
//
// MayServe is strictly read-only and never consumes candidate. On false, the
// caller must try the next candidate and refuse only when none remains.
func (l *LearnedMarkRule5Lookup) MayServe(candidate *models.Mock, liveEntries []ClearIDEntry) bool {
	if l == nil || candidate == nil || len(liveEntries) == 0 {
		return true
	}
	if l.beforeFirstTest {
		return true
	}
	candEntries := l.extractCached(candidate)
	diffs := diffClearIDEntriesForMayServe(candEntries, liveEntries)
	if len(diffs) == 0 {
		return true
	}
	return l.mayServeWithDiffs(candidate, liveEntries, diffs)
}

func (l *LearnedMarkRule5Lookup) mayServeWithDiffs(candidate *models.Mock, liveEntries []ClearIDEntry, diffs []mayServeDiff) bool {
	if l == nil || candidate == nil || len(diffs) == 0 {
		return true
	}
	if l.beforeFirstTest {
		return true
	}
	l.SetLiveEntries(liveEntries)
	for _, d := range diffs {
		recVal := d.recVal
		if l.isFieldExplicitlyPIIMasked(candidate, d.field, recVal, d.liveVal) {
			if len(d.extraCands) == 0 {
				continue
			}
			// On a longer live list (candOnly empty), a masked first element
			// must not hide an unmasked candidate element when judging an extra
			// live item.
			unmaskedRec := ""
			for _, alt := range d.extraCands {
				if !l.isFieldExplicitlyPIIMasked(candidate, d.field, alt, d.liveVal) {
					unmaskedRec = alt
					break
				}
			}
			if unmaskedRec == "" {
				continue
			}
			recVal = unmaskedRec
		}
		if l.RefusesField(candidate, d.field, recVal, d.liveVal) {
			return false
		}
	}
	return true
}

func (l *LearnedMarkRule5Lookup) isFieldExplicitlyPIIMasked(candidate *models.Mock, field, recVal, liveVal string) bool {
	if authid.IsMasked(recVal) || strings.Contains(recVal, "KEPLOY_REDACTED") || strings.Contains(liveVal, "KEPLOY_REDACTED") {
		return true
	}
	if candidate == nil {
		return false
	}
	if !mocknoise.HasMaskedValues(candidate) && strings.TrimSpace(candidate.Spec.Metadata["keployPIIUnmasked"]) == "" {
		return false
	}
	rpm := l.piiOnlyRequestPlaceMatcherFor(candidate)
	return rpm != nil && rpm.IsPlaceMasked(field, recVal)
}

// diffClearIDEntriesForMayServe computes the differing (field, recVal, liveVal)
// pairs between candEntries and liveEntries. For each field in liveEntries it
// cancels equal values 1-to-1 (multiset equality, order-independent) and pairs
// remaining live values against remaining candidate values (or candVals[0] when
// live is a strict superset of candidate, such as ["cust-A","vip","cust-C"] vs
// ["cust-A","vip"]).
func diffClearIDEntriesForMayServe(candEntries, liveEntries []ClearIDEntry) []mayServeDiff {
	if len(liveEntries) == 0 {
		return nil
	}
	liveOrder := make([]string, 0, len(liveEntries))
	liveByField := make(map[string][]string, len(liveEntries))
	for _, e := range liveEntries {
		if e.Field == "" || e.Value == "" {
			continue
		}
		if _, seen := liveByField[e.Field]; !seen {
			liveOrder = append(liveOrder, e.Field)
		}
		liveByField[e.Field] = append(liveByField[e.Field], e.Value)
	}
	if len(liveOrder) == 0 {
		return nil
	}

	candByField := make(map[string][]string, len(candEntries))
	for _, e := range candEntries {
		if e.Field == "" || e.Value == "" {
			continue
		}
		candByField[e.Field] = append(candByField[e.Field], e.Value)
	}

	var diffs []mayServeDiff
	for _, field := range liveOrder {
		liveVals := liveByField[field]
		candVals := candByField[field]
		if len(candVals) == 0 {
			for _, alt := range normalizedLearnedFieldNames(field) {
				if altVals := candByField[alt]; len(altVals) > 0 {
					candVals = altVals
					break
				}
			}
		}

		// Fast path for the common 1-value scalar field.
		if len(liveVals) == 1 && len(candVals) == 1 {
			if liveVals[0] != candVals[0] {
				diffs = append(diffs, mayServeDiff{
					field:   field,
					recVal:  candVals[0],
					liveVal: liveVals[0],
				})
			}
			continue
		}

		candCounts := make(map[string]int, len(candVals))
		for _, rv := range candVals {
			candCounts[rv]++
		}
		var liveOnly []string
		for _, lv := range liveVals {
			if candCounts[lv] > 0 {
				candCounts[lv]--
			} else {
				liveOnly = append(liveOnly, lv)
			}
		}
		if len(liveOnly) == 0 {
			continue
		}

		liveCounts := make(map[string]int, len(liveVals))
		for _, lv := range liveVals {
			liveCounts[lv]++
		}
		var candOnly []string
		for _, rv := range candVals {
			if liveCounts[rv] > 0 {
				liveCounts[rv]--
			} else {
				candOnly = append(candOnly, rv)
			}
		}

		for i, lv := range liveOnly {
			var rv string
			var extraCands []string
			switch {
			case i < len(candOnly):
				rv = candOnly[i]
			case len(candOnly) > 0:
				rv = candOnly[0]
			case len(candVals) > 0:
				rv = candVals[0]
				if len(candVals) > 1 {
					extraCands = candVals[1:]
				}
			}
			diffs = append(diffs, mayServeDiff{
				field:      field,
				recVal:     rv,
				liveVal:    lv,
				extraCands: extraCands,
			})
		}
	}
	return diffs
}
