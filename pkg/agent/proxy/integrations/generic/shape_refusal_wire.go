package generic

import (
	"bytes"
	"context"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	genericShapeRefusalListUUIDField = "list_uuid"
	genericShapeRefusalMetaField     = "__meta"
	genericShapeRefusalDistinctVal   = "distinct_answers"
)

// tryGenericOutsideWriteShapeRefusal uses the shared per-shape finished
// ShapeRefusalIndex (integrations.LoadOrBuildShapeRefusalIndex) so 200
// concurrent Generic or SQL Server outside data-bearing writes carrying
// never-recorded list UUIDs refuse in O(len(liveKeys)) with 0 recording loads
// after a single shared pass, even when recordings carry PII masks (e.g.
// masked email alongside clear request_id / lines[*].line_id UUIDs).
//
// Returns (handled=true, refusePause=true) ONLY when:
//   - ctx is cancelled/expired (unfinished search answers/confirms nothing), OR
//   - the finished index proves >=2 recordings of this shape exist with
//     distinct data answers, zero bare receipts, zero undecided/wildcard-masked
//     recordings, and at least one non-inbound non-bound live list UUID is
//     absent from every recording of this shape.
func tryGenericOutsideWriteShapeRefusal(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	liveRaw []byte,
	liveShapeKey string,
	pool []*models.Mock,
	includeSpentBg bool,
	inOpenTest bool,
	atAppStart bool,
	isBrokerWrite bool,
	isLockShape bool,
	echo *genericDynamicEchoState,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	baseOpts dynamicval.Options,
) (handled bool, refusePause bool) {
	if ctx != nil && ctx.Err() != nil {
		return true, true
	}
	if shapeBucketFastPathBypassed() || mockDb == nil || atAppStart || isBrokerWrite || isLockShape || liveShapeKey == "" {
		return false, false
	}
	if isGenericOutsideHandshakeOrLogin(liveRaw) || hasPayloadHook() {
		return false, false
	}
	liveListUUIDs := genericLiveJSONListUUIDsWithAppMade(liveRaw, nil)
	if len(liveListUUIDs) == 0 {
		return false, false
	}
	liveKeys := make([]integrations.ShapeRefusalKey, 0, len(liveListUUIDs))
	for _, u := range liveListUUIDs {
		if baseOpts.IsKnownRecordedValue != nil && baseOpts.IsKnownRecordedValue(u) {
			return false, false
		}
		if baseOpts.LookupInboundRecHashes != nil && len(baseOpts.LookupInboundRecHashes(u)) > 0 {
			continue
		}
		if echo != nil && echo.hasBoundLiveVal(scopeKey, hasScope, u) {
			continue
		}
		liveKeys = append(liveKeys, integrations.ShapeRefusalKey{
			Field: genericShapeRefusalListUUIDField,
			Value: strings.ToLower(u),
		})
	}
	if len(liveKeys) == 0 {
		return false, false
	}

	var spentBg []*models.Mock
	if includeSpentBg {
		spentBg = integrations.SpentBackground(mockDb, models.GENERIC)
	}
	if len(pool)+len(spentBg) < 2 {
		return false, false
	}

	// Scope shape key by open-test/spent visibility so inOpenTest and gap
	// never mix different candidate pools inside the shared cache.
	scopePrefix := "owr:gap:"
	if inOpenTest {
		scopePrefix = "owr:open:"
	}
	if includeSpentBg {
		scopePrefix += "sp:"
	}
	cfgShape := scopePrefix + liveShapeKey

	var (
		hasFirstAns     bool
		firstAns        []byte
		distinctEmitted bool
	)

	rootDb := unwrapGenericBaseDB(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}

	res := integrations.LoadOrBuildShapeRefusalIndex(ctx, mockDb, integrations.ShapeRefusalConfig{
		Kind:  models.GENERIC,
		Shape: cfgShape,
		Stream: func(sCtx context.Context, visit func(m *models.Mock) bool) error {
			seenPtr := make(map[*models.Mock]struct{}, len(pool)+len(spentBg))
			seenNames := make(map[string]struct{}, len(pool)+len(spentBg))
			for i, m := range pool {
				if i&255 == 0 && sCtx != nil && sCtx.Err() != nil {
					return sCtx.Err()
				}
				if m == nil {
					continue
				}
				if _, dup := seenPtr[m]; dup {
					continue
				}
				seenPtr[m] = struct{}{}
				if m.Name != "" {
					seenNames[m.Name] = struct{}{}
				}
				if !visit(m) {
					return nil
				}
			}
			for i, m := range spentBg {
				if i&255 == 0 && sCtx != nil && sCtx.Err() != nil {
					return sCtx.Err()
				}
				if m == nil {
					continue
				}
				if _, dup := seenPtr[m]; dup {
					continue
				}
				seenPtr[m] = struct{}{}
				if m.Name != "" {
					seenNames[m.Name] = struct{}{}
				}
				if !visit(m) {
					return nil
				}
			}
			var loadErr error
			var visitedRec int
			cb := func(name string, load func() (*models.Mock, error)) bool {
				visitedRec++
				if visitedRec&255 == 0 && sCtx != nil && sCtx.Err() != nil {
					loadErr = sCtx.Err()
					return false
				}
				if name != "" {
					if _, dup := seenNames[name]; dup {
						return true
					}
				}
				m, err := load()
				if err != nil {
					loadErr = err
					return false
				}
				if m == nil || m.Kind != models.GENERIC {
					return true
				}
				if m.Name != "" {
					seenNames[m.Name] = struct{}{}
				}
				if !visit(m) {
					return false
				}
				return true
			}
			var whole bool
			var rerr error
			if _, hasAll := rootDb.(integrations.AllRecordedSetRanger); hasAll {
				whole, rerr = integrations.RangeAllRecordedSet(rootDb, cb)
			} else if _, hasRec := rootDb.(integrations.RecordedSetRanger); hasRec {
				whole, rerr = integrations.RangeRecordedSet(rootDb, models.GENERIC, cb)
			}
			if loadErr != nil {
				return loadErr
			}
			if rerr != nil {
				return rerr
			}
			if !whole && visitedRec > 0 && sCtx != nil && sCtx.Err() != nil {
				return sCtx.Err()
			}
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeRefusalRecordingFacts {
			if m == nil || len(m.Spec.GenericRequests) == 0 {
				return integrations.ShapeRefusalRecordingFacts{Skip: true}
			}
			if !genericOutsideMockBelongsToNoTest(mockDb, m) && (!inOpenTest || !integrations.InBackground(mockDb, m.Name)) {
				return integrations.ShapeRefusalRecordingFacts{Skip: true}
			}
			raw, okR := mockRecordedRawBounded(m)
			if !okR || len(raw) == 0 {
				return integrations.ShapeRefusalRecordingFacts{Skip: true}
			}
			recShape := genericOutsidePauseShapeKey(raw, [][]byte{raw}, nil)
			if recShape != liveShapeKey {
				return integrations.ShapeRefusalRecordingFacts{Skip: true}
			}
			facts := integrations.ShapeRefusalRecordingFacts{
				Name:        m.Name,
				BareReceipt: genericMockIsBareReceipt(m),
			}
			ans := genericCanonicalAnswerBytesForPause(m)
			if !hasFirstAns {
				hasFirstAns = true
				firstAns = ans
			} else if !distinctEmitted && !bytes.Equal(firstAns, ans) {
				distinctEmitted = true
				facts.Keys = append(facts.Keys, integrations.ShapeRefusalKey{
					Field: genericShapeRefusalMetaField,
					Value: genericShapeRefusalDistinctVal,
				})
			}
			recListUUIDs := genericLiveJSONListUUIDsWithAppMade(raw, nil)
			if len(recListUUIDs) == 0 {
				// Recording of the same shape without extractable list UUIDs:
				// fail closed as undecided so Query never false-refuses.
				facts.Undecided = true
				return facts
			}
			if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
				listMarked, wildcardMarked := genericNoiseMasksListUUIDs(m.Noise, recListUUIDs, raw)
				if wildcardMarked {
					facts.MarkedFields = append(facts.MarkedFields, "*")
				} else if listMarked {
					facts.MarkedFields = append(facts.MarkedFields, genericShapeRefusalListUUIDField)
				}
			}
			for _, u := range recListUUIDs {
				facts.Keys = append(facts.Keys, integrations.ShapeRefusalKey{
					Field: genericShapeRefusalListUUIDField,
					Value: strings.ToLower(u),
				})
			}
			return facts
		},
	})

	if res.Err != nil {
		if ctx != nil && ctx.Err() != nil {
			return true, true
		}
		return false, false
	}
	if res.Status != integrations.ShapeRefusalBuildComplete || res.Index == nil {
		return false, false
	}
	if res.Index.HasBareReceipt() || res.Index.NumRecordings() < 2 {
		return false, false
	}
	if !res.Index.HasKey(integrations.ShapeRefusalKey{
		Field: genericShapeRefusalMetaField,
		Value: genericShapeRefusalDistinctVal,
	}) {
		return false, false
	}
	q := res.Index.Query(liveKeys, true, nil)
	if q.Outcome == integrations.ShapeRefusalDefinitelyNone {
		return true, true
	}
	return false, false
}

// genericNoiseMasksListUUIDs checks whether any pattern in noise masks one of
// recListUUIDs or the full request payload, avoiding regexp.Compile on simple
// anchored literal PII patterns (`^literal\.value$`) that appear on 30,000
// masked recordings.
func genericNoiseMasksListUUIDs(noise []string, recListUUIDs []string, raw []byte) (listMarked bool, wildcardMarked bool) {
	var complexPatterns []string
	for _, p := range noise {
		if p == "" {
			continue
		}
		if lit, ok := unescapeSimpleAnchoredLiteralRegex(p); ok {
			for _, u := range recListUUIDs {
				if strings.EqualFold(lit, u) || strings.Contains(strings.ToLower(u), strings.ToLower(lit)) {
					return true, false
				}
			}
			continue
		}
		complexPatterns = append(complexPatterns, p)
	}
	if len(complexPatterns) == 0 {
		return false, false
	}
	nc := util.NewNoiseChecker(complexPatterns)
	if len(raw) > 0 && nc.IsNoisy(string(raw)) {
		return true, true
	}
	for _, u := range recListUUIDs {
		if nc.IsNoisy(u) || nc.IsNoisyWithin(u) {
			return true, false
		}
	}
	return false, false
}

// unescapeSimpleAnchoredLiteralRegex recognizes patterns of the form `^...$`
// whose body contains only literal characters and simple escaped punctuation
// (like `\.`, `\-`, `\+`, `\_`, `\/`, `\:`, `\@`) as emitted by PII masking,
// returning the unescaped literal without compiling a regexp.
func unescapeSimpleAnchoredLiteralRegex(pattern string) (string, bool) {
	if len(pattern) < 3 || pattern[0] != '^' || pattern[len(pattern)-1] != '$' {
		return "", false
	}
	inner := pattern[1 : len(pattern)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) {
				return "", false
			}
			next := inner[i+1]
			switch next {
			case '.', '-', '+', '_', '/', ':', '@', '?', '*', '[', ']', '(', ')', '{', '}', '^', '$', '|', '\\':
				b.WriteByte(next)
				i++
				continue
			default:
				return "", false
			}
		}
		switch c {
		case '.', '*', '+', '?', '[', ']', '(', ')', '{', '}', '|', '^', '$':
			return "", false
		}
		b.WriteByte(c)
	}
	return b.String(), true
}
