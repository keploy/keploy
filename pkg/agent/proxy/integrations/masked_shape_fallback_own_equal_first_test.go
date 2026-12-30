package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type ownEqualPlaceFormSpec struct {
	name          string
	maskedField   string
	customerField string
	regionField   string
	makeMock      func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock
	extract       func(*models.Mock) []ClearIDEntry
}

func buildOwnEqualPlaceForms() []ownEqualPlaceFormSpec {
	makeMeta := func(maskedVal, custVal, regionVal string) map[string]string {
		meta := map[string]string{
			"masked":   maskedVal,
			"customer": custVal,
		}
		if regionVal != "" {
			meta["region"] = regionVal
		}
		return meta
	}
	makeNoise := func(field string, mark bool) map[string][]string {
		if !mark {
			return nil
		}
		return map[string][]string{field: nil}
	}
	extractFor := func(maskedField, custField, regionField string) func(*models.Mock) []ClearIDEntry {
		return func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			out := []ClearIDEntry{
				{Field: maskedField, Value: m.Spec.Metadata["masked"]},
				{Field: custField, Value: m.Spec.Metadata["customer"]},
			}
			if reg := m.Spec.Metadata["region"]; reg != "" {
				out = append(out, ClearIDEntry{Field: regionField, Value: reg})
			}
			return out
		}
	}

	return []ownEqualPlaceFormSpec{
		{
			name:          "json_body",
			maskedField:   "body.phone_last4",
			customerField: "body.customer",
			regionField:   "body.region",
			makeMock: func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock {
				return &models.Mock{
					Name: name,
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{
							Method: models.Method("POST"),
							URL:    "http://shop.local/sms",
							Header: map[string]string{"Content-Type": "application/json"},
							Body:   fmt.Sprintf(`{"phone_last4":%q,"customer":%q}`, maskedVal, custVal),
						},
						Metadata:     makeMeta(maskedVal, custVal, regionVal),
						ReqBodyNoise: makeNoise("body.customer", markCust),
					},
				}
			},
			extract: extractFor("body.phone_last4", "body.customer", "body.region"),
		},
		{
			name:          "form",
			maskedField:   "form.phone_last4",
			customerField: "form.customer",
			regionField:   "form.region",
			makeMock: func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock {
				return &models.Mock{
					Name: name,
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{
							Method: models.Method("POST"),
							URL:    "http://shop.local/sms-form",
							Header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
							Body:   fmt.Sprintf("phone_last4=%s&customer=%s", maskedVal, custVal),
						},
						Metadata:     makeMeta(maskedVal, custVal, regionVal),
						ReqBodyNoise: makeNoise("form.customer", markCust),
					},
				}
			},
			extract: extractFor("form.phone_last4", "form.customer", "form.region"),
		},
		{
			name:          "grpc_message",
			maskedField:   "m0.1",
			customerField: "m0.2",
			regionField:   "m0.3",
			makeMock: func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock {
				return &models.Mock{
					Name: name,
					Kind: models.GRPC_EXPORT,
					Spec: models.MockSpec{
						GRPCReq: &models.GrpcReq{
							Headers: models.GrpcHeaders{
								PseudoHeaders: map[string]string{":path": "/shop.Shop/Sms"},
							},
						},
						Metadata:     makeMeta(maskedVal, custVal, regionVal),
						ReqBodyNoise: makeNoise("m0.2", markCust),
					},
				}
			},
			extract: extractFor("m0.1", "m0.2", "m0.3"),
		},
		{
			name:          "sql_values",
			maskedField:   "param.1",
			customerField: "param.2",
			regionField:   "param.3",
			makeMock: func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock {
				return &models.Mock{
					Name: name,
					Kind: models.MySQL,
					Spec: models.MockSpec{
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{
									Query: "INSERT INTO sms (last4, customer) VALUES (?, ?)",
								},
							},
						}},
						Metadata:     makeMeta(maskedVal, custVal, regionVal),
						ReqBodyNoise: makeNoise("param.2", markCust),
					},
				}
			},
			extract: extractFor("param.1", "param.2", "param.3"),
		},
		{
			name:          "key_value",
			maskedField:   "kv.last4",
			customerField: "kv.customer",
			regionField:   "kv.region",
			makeMock: func(name, maskedVal, custVal, regionVal string, markCust bool) *models.Mock {
				meta := makeMeta(maskedVal, custVal, regionVal)
				meta["type"] = "SET"
				return &models.Mock{
					Name: name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						GenericRequests: []models.Payload{{
							Message: []models.OutputBinary{{
								Type: models.String,
								Data: fmt.Sprintf(`RPUSH sms {"customer":%q,"last4":%q}`, custVal, maskedVal),
							}},
						}},
						Metadata:     meta,
						ReqBodyNoise: makeNoise("kv.customer", markCust),
					},
				}
			},
			extract: extractFor("kv.last4", "kv.customer", "kv.region"),
		},
	}
}

func TestSelectOwnMaskedShapeFallback_OwnEqualBeforeCaseDAndRule5(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+919104414487")

	type posSpec struct {
		name  string
		order [3]string
	}
	positions := []posSpec{
		{name: "B_first", order: [3]string{"cust-b", "cust-a", "cust-a"}},
		{name: "B_middle", order: [3]string{"cust-a", "cust-b", "cust-a"}},
		{name: "B_last", order: [3]string{"cust-a", "cust-a", "cust-b"}},
	}

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	var nextGen uint64 = 500
	buildSetWithTwoTests := func(pf ownEqualPlaceFormSpec, pos posSpec, markCust bool) (open []*models.Mock, fullSet []*models.Mock, owner map[string]string) {
		owner = make(map[string]string, 3)
		open = make([]*models.Mock, 0, 3)
		// Include an earlier test of the EXACT same shape (test 1, before t0)
		// alongside the open test (test 5, at t0) matching real multi-test sets.
		earlier := []*models.Mock{
			pf.makeMock(pf.name+"-"+pos.name+"-t1-a1", "3428", "cust-a", "", markCust),
			pf.makeMock(pf.name+"-"+pos.name+"-t1-a2", "3428", "cust-a", "", markCust),
			pf.makeMock(pf.name+"-"+pos.name+"-t1-b1", "3428", "cust-b", "", markCust),
		}
		for i, m := range earlier {
			m.Spec.ReqTimestampMock = t0.Add(-time.Minute + time.Duration(i)*time.Second)
		}
		for i, cust := range pos.order {
			name := fmt.Sprintf("%s-%s-t5-%d", pf.name, pos.name, i+1)
			m := pf.makeMock(name, fmt.Sprintf("787%d", i+1), cust, "", markCust)
			m.Spec.ReqTimestampMock = t0.Add(time.Duration(i) * time.Second)
			if m.Spec.HTTPReq != nil {
				if m.Spec.HTTPReq.Header == nil {
					m.Spec.HTTPReq.Header = map[string]string{}
				}
				m.Spec.HTTPReq.Header["X-Call-Seq"] = fmt.Sprintf("%d", i+1)
			}
			if m.Spec.HTTP2Req != nil {
				if m.Spec.HTTP2Req.Headers == nil {
					m.Spec.HTTP2Req.Headers = map[string]string{}
				}
				m.Spec.HTTP2Req.Headers["x-call-seq"] = fmt.Sprintf("%d", i+1)
			}
			if m.Spec.GRPCReq != nil {
				if m.Spec.GRPCReq.Headers.OrdinaryHeaders == nil {
					m.Spec.GRPCReq.Headers.OrdinaryHeaders = map[string]string{}
				}
				m.Spec.GRPCReq.Headers.OrdinaryHeaders["x-call-seq"] = fmt.Sprintf("%d", i+1)
			}
			if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
				m.Spec.GenericRequests[0].Message[0].Data += fmt.Sprintf(" #seq=%d", i+1)
			}
			open = append(open, m)
			owner[name] = cust
		}
		fullSet = make([]*models.Mock, 0, len(earlier)+len(open))
		fullSet = append(fullSet, earlier...)
		fullSet = append(fullSet, open...)
		return open, fullSet, owner
	}

	newStore := func(open, fullSet []*models.Mock) *recordedSetTestStore {
		nextGen++
		ownMap := make(map[string]bool, len(open))
		mappedOther := make(map[string]bool, len(fullSet))
		for _, m := range open {
			ownMap[m.Name] = true
		}
		for _, m := range fullSet {
			if !ownMap[m.Name] {
				mappedOther[m.Name] = true
			}
		}
		return &recordedSetTestStore{
			fakes:      df,
			setGen:     nextGen,
			allMocks:   fullSet,
			owned:      open,
			ownMock:    ownMap,
			mapped:     mappedOther,
			usedMock:   make(map[string]bool, len(open)),
			rangeWhole: true,
		}
	}

	unusedOf := func(open []*models.Mock, used map[string]bool) []*models.Mock {
		out := make([]*models.Mock, 0, len(open))
		for _, m := range open {
			if !used[m.Name] {
				out = append(out, m)
			}
		}
		return out
	}

	for _, pf := range buildOwnEqualPlaceForms() {
		t.Run(pf.name, func(t *testing.T) {
			liveFor := func(cust string) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: pf.maskedField, Value: "4487"},
					{Field: pf.customerField, Value: cust},
				}
			}

			for _, pos := range positions {
				t.Run("own_equal_before_caseD/"+pos.name, func(t *testing.T) {
					// Lookup that misses every value: the own-equal-first guard
					// MUST serve the open test's unused own equal recording
					// before Case D is consulted, while still refusing extra A
					// and never-recorded C.
					missLookup := func(_, _ string) bool { return false }

					t.Run("AAB_all_served", func(t *testing.T) {
						open, fullSet, owner := buildSetWithTwoTests(pf, pos, false)
						db := newStore(open, fullSet)
						for step, wantCust := range []string{"cust-a", "cust-a", "cust-b"} {
							got, ok := SelectOwnMaskedShapeFallbackWithLookup(
								db, liveFor(wantCust), unusedOf(open, db.usedMock), missLookup, pf.extract,
							)
							if !ok || got == nil || owner[got.Name] != wantCust {
								t.Fatalf("step %d (%s): got (%v, %v), want own %s", step+1, wantCust, got, ok, wantCust)
							}
							db.usedMock[got.Name] = true
						}
					})

					t.Run("AA_extraA_B_refuses_extraA_preserves_B", func(t *testing.T) {
						open, fullSet, owner := buildSetWithTwoTests(pf, pos, false)
						db := newStore(open, fullSet)
						for i := 0; i < 2; i++ {
							got, ok := SelectOwnMaskedShapeFallbackWithLookup(
								db, liveFor("cust-a"), unusedOf(open, db.usedMock), missLookup, pf.extract,
							)
							if !ok || got == nil || owner[got.Name] != "cust-a" {
								t.Fatalf("A#%d: got (%v, %v), want own cust-a", i+1, got, ok)
							}
							db.usedMock[got.Name] = true
						}
						if gotExtra, okExtra := SelectOwnMaskedShapeFallbackWithLookup(
							db, liveFor("cust-a"), unusedOf(open, db.usedMock), missLookup, pf.extract,
						); okExtra || gotExtra != nil {
							t.Fatalf("extra A must be refused, got (%v, %v)", gotExtra, okExtra)
						}
						gotB, okB := SelectOwnMaskedShapeFallbackWithLookup(
							db, liveFor("cust-b"), unusedOf(open, db.usedMock), missLookup, pf.extract,
						)
						if !okB || gotB == nil || owner[gotB.Name] != "cust-b" {
							t.Fatalf("B after refused extra A: got (%v, %v), want own cust-b", gotB, okB)
						}
					})

					t.Run("never_recorded_C_refused", func(t *testing.T) {
						open, fullSet, _ := buildSetWithTwoTests(pf, pos, false)
						db := newStore(open, fullSet)
						if gotC, okC := SelectOwnMaskedShapeFallbackWithLookup(
							db, liveFor("cust-c"), unusedOf(open, db.usedMock), missLookup, pf.extract,
						); okC || gotC != nil {
							t.Fatalf("never-recorded cust-c must be refused, got (%v, %v)", gotC, okC)
						}
					})
				})

				t.Run("own_equal_before_rule5/"+pos.name, func(t *testing.T) {
					open, fullSet, owner := buildSetWithTwoTests(pf, pos, true)
					db := newStore(open, fullSet)
					for i := 0; i < 2; i++ {
						got, ok := SelectByLearnedMarkPrecedenceWithRule5(
							db, liveFor("cust-a"), unusedOf(open, db.usedMock), fullSet, df, pf.extract, nil, nil, nil,
						)
						if !ok || got == nil || owner[got.Name] != "cust-a" {
							t.Fatalf("Rule 5 A#%d: got (%v, %v), want own cust-a", i+1, got, ok)
						}
						db.usedMock[got.Name] = true
					}
					if gotExtra, okExtra := SelectByLearnedMarkPrecedenceWithRule5(
						db, liveFor("cust-a"), unusedOf(open, db.usedMock), fullSet, df, pf.extract, nil, nil, nil,
					); okExtra || gotExtra != nil {
						t.Fatalf("Rule 5 extra A must be refused, got (%v, %v)", gotExtra, okExtra)
					}
					gotB, okB := SelectByLearnedMarkPrecedenceWithRule5(
						db, liveFor("cust-b"), unusedOf(open, db.usedMock), fullSet, df, pf.extract, nil, nil, nil,
					)
					if !okB || gotB == nil || owner[gotB.Name] != "cust-b" {
						t.Fatalf("Rule 5 B after refused extra A: got (%v, %v), want own cust-b", gotB, okB)
					}
				})
			}
		})
	}
}

func TestWholeShapeCache_TwoExtractorsSameKindBothOrders(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+919202260202")

	mkH2 := func(name, cust string, markCust bool) *models.Mock {
		var noise map[string][]string
		if markCust {
			noise = map[string][]string{"body.customer": nil, "body.last4": nil}
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{
					Method:    models.Method("POST"),
					Authority: "127.0.0.1:8097",
					URL:       "/sms",
				},
				Metadata:     map[string]string{"customer": cust, "last4": "4539"},
				ReqBodyNoise: noise,
			},
		}
	}

	// Extractor A includes path.0; Extractor B includes body fields only.
	extractWithPath := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "path.0", Value: "sms"},
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
		}
	}
	extractBodyOnly := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
		}
	}

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	earlier := mkH2("h2-t0-a1", "cust-a", true)
	earlier.Spec.ReqTimestampMock = t0.Add(-time.Minute)
	mA1 := mkH2("h2-a1", "cust-a", true)
	mA1.Spec.ReqTimestampMock = t0
	mA2 := mkH2("h2-a2", "cust-a", true)
	mA2.Spec.ReqTimestampMock = t0.Add(time.Second)
	mA2.Spec.HTTP2Req.Headers = map[string]string{"x-call-seq": "2"}
	mB1 := mkH2("h2-b1", "cust-b", true)
	mB1.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
	mocks := []*models.Mock{mA1, mA2, mB1}
	allMocks := []*models.Mock{earlier, mA1, mA2, mB1}
	ownMap := map[string]bool{"h2-a1": true, "h2-a2": true, "h2-b1": true}
	lookupWithPath := func(field, val string) bool {
		return (field == "path.0" && val == "sms") ||
			(field == "body.customer" && (val == "cust-a" || val == "cust-b"))
	}
	liveWithPathC := []ClearIDEntry{
		{Field: "path.0", Value: "sms"},
		{Field: "body.customer", Value: "cust-c"},
		{Field: "body.last4", Value: "0202"},
	}
	liveBodyOnlyC := []ClearIDEntry{
		{Field: "body.customer", Value: "cust-c"},
		{Field: "body.last4", Value: "0202"},
	}

	t.Run("fallback_first_then_rule5", func(t *testing.T) {
		db := &recordedSetTestStore{
			fakes: df, setGen: 901, allMocks: allMocks, owned: mocks, ownMock: ownMap, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveWithPathC, mocks, lookupWithPath, extractWithPath); ok || got != nil {
			t.Fatalf("fallback first: expected refusal for cust-c, got (%v, %v)", got, ok)
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveBodyOnlyC, mocks, allMocks, df, extractBodyOnly, nil, nil, nil); ok || got != nil {
			t.Fatalf("rule5 second (different extractor): expected refusal for cust-c, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5_first_then_fallback", func(t *testing.T) {
		db := &recordedSetTestStore{
			fakes: df, setGen: 902, allMocks: allMocks, owned: mocks, ownMock: ownMap, rangeWhole: true,
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveBodyOnlyC, mocks, allMocks, df, extractBodyOnly, nil, nil, nil); ok || got != nil {
			t.Fatalf("rule5 first: expected refusal for cust-c, got (%v, %v)", got, ok)
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveWithPathC, mocks, lookupWithPath, extractWithPath); ok || got != nil {
			t.Fatalf("fallback second (different extractor): expected refusal for cust-c, got (%v, %v)", got, ok)
		}
	})

	t.Run("same_pc_closure_factory_incomplete_never_refuses", func(t *testing.T) {
		makeExtractor := func(includePath bool) func(*models.Mock) []ClearIDEntry {
			return func(m *models.Mock) []ClearIDEntry {
				var out []ClearIDEntry
				if includePath {
					out = append(out, ClearIDEntry{Field: "path.0", Value: "sms"})
				}
				out = append(out,
					ClearIDEntry{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
					ClearIDEntry{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
				)
				return out
			}
		}
		extWithPath := makeExtractor(true)
		extBodyOnly := makeExtractor(false)

		db1 := &recordedSetTestStore{
			fakes: df, setGen: 903, allMocks: allMocks, owned: mocks, ownMock: ownMap, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db1, liveWithPathC, mocks, lookupWithPath, extWithPath); ok || got != nil {
			t.Fatalf("same-PC fallback first: expected refusal, got (%v, %v)", got, ok)
		}
		// Second mismatched closure sharing the same PC gets missing shape -> incomplete never refuses.
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db1, liveBodyOnlyC, mocks, allMocks, df, extBodyOnly, nil, nil, nil); !ok || got == nil {
			t.Fatalf("same-PC rule5 second (missing shape): incomplete must not refuse, got (%v, %v)", got, ok)
		}
	})
}

// ramResidentRecordedSetStore mimics MockManager on a RAM-resident test set:
// RangeRecordedSetRequestsOnly returns (false, nil) (RecordedOfKind == nil),
// while RangeAllRecordedSetRequestsOnly enumerates the full resident set.
type ramResidentRecordedSetStore struct {
	recordedSetTestStore
}

func (s *ramResidentRecordedSetStore) RangeRecordedSetRequestsOnly(_ MockMemDb, _ models.Kind, _ func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return false, nil
}

func (s *ramResidentRecordedSetStore) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if !s.rangeWhole {
		return false, nil
	}
	for _, m := range s.allMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

// allOnlyRecordedSetStore implements ONLY AllRecordedSetRequestsOnlyRanger
// (not RecordedSetRequestsOnlyRanger or RecordedSetRanger) to verify
// hasKindRecordedSetRanger accepts all-kind rangers too.
type allOnlyRecordedSetStore struct {
	MockMemDb
	fakes      *mocknoise.DeliveredFakes
	setGen     uint64
	allMocks   []*models.Mock
	owned      []*models.Mock
	ownMock    map[string]bool
	rangeWhole bool
	kept       map[any]any
}

func (s *allOnlyRecordedSetStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return s.fakes
}

func (s *allOnlyRecordedSetStore) RecordedSetGen() uint64 { return s.setGen }

func (s *allOnlyRecordedSetStore) Keep(key any, init func() any) (any, bool) {
	if s.kept == nil {
		s.kept = make(map[any]any)
	}
	if v, ok := s.kept[key]; ok {
		return v, true
	}
	v := init()
	s.kept[key] = v
	return v, true
}

func (s *allOnlyRecordedSetStore) IsCurrentTestMock(m *models.Mock) bool {
	return m != nil && s.ownMock[m.Name]
}

func (s *allOnlyRecordedSetStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return s.setGen, s.owned, true
}

func (s *allOnlyRecordedSetStore) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if !s.rangeWhole {
		return false, nil
	}
	for _, m := range s.allMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func TestWholeShapeRAMResidentSetFallback_Rule5AndCaseD(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+919104414487")

	mkHTTP := func(name, cust string, markCust bool) *models.Mock {
		var noise map[string][]string
		if markCust {
			noise = map[string][]string{"body.customer": nil, "body.last4": nil}
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/sms",
				},
				Metadata:     map[string]string{"customer": cust, "last4": "4539"},
				ReqBodyNoise: noise,
			},
		}
	}
	// Include a mock of a different kind in the full resident set to ensure
	// visit filters m.Kind != kind cleanly.
	otherKind := &models.Mock{
		Name: "other-kind-grpc",
		Kind: models.GRPC_EXPORT,
		Spec: models.MockSpec{
			Metadata: map[string]string{"customer": "cust-z", "last4": "9999"},
		},
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
		}
	}

	// Open test holds A, A, B at t0 while an earlier test in the RAM-resident
	// set holds cust-a at t0-1m so Step 2(c) is proven ONLY when
	// RangeAllRecordedSetRequestsOnly is consulted.
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	earlierA := mkHTTP("ram-t1-a1", "cust-a", true)
	earlierA.Spec.ReqTimestampMock = t0.Add(-time.Minute)
	openA1 := mkHTTP("ram-t2-a1", "cust-a", true)
	openA1.Spec.ReqTimestampMock = t0
	openA2 := mkHTTP("ram-t2-a2", "cust-a", true)
	openA2.Spec.ReqTimestampMock = t0.Add(time.Second)
	openA2.Spec.HTTPReq.Header = map[string]string{"X-Call-Seq": "2"}
	openMock := mkHTTP("ram-t2-b", "cust-b", true)
	openMock.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
	openMocks := []*models.Mock{openA1, openA2, openMock}
	fullSet := []*models.Mock{
		otherKind,
		earlierA,
		openA1,
		openA2,
		openMock,
	}
	ownMap := map[string]bool{"ram-t2-a1": true, "ram-t2-a2": true, "ram-t2-b": true}
	lookup := func(field, val string) bool {
		return field == "body.customer" && (val == "cust-a" || val == "cust-b")
	}
	liveC := []ClearIDEntry{
		{Field: "body.customer", Value: "cust-c"},
		{Field: "body.last4", Value: "4487"},
	}
	liveB := []ClearIDEntry{
		{Field: "body.customer", Value: "cust-b"},
		{Field: "body.last4", Value: "4487"},
	}

	stores := []struct {
		name string
		db   MockMemDb
	}{
		{
			name: "recorded_of_kind_false_falls_back_to_all",
			db: &ramResidentRecordedSetStore{
				recordedSetTestStore: recordedSetTestStore{
					fakes:      df,
					setGen:     951,
					allMocks:   fullSet,
					owned:      openMocks,
					ownMock:    ownMap,
					rangeWhole: true,
				},
			},
		},
		{
			name: "all_recorded_set_ranger_only",
			db: &allOnlyRecordedSetStore{
				fakes:      df,
				setGen:     952,
				allMocks:   fullSet,
				owned:      openMocks,
				ownMock:    ownMap,
				rangeWhole: true,
			},
		},
	}

	for _, sc := range stores {
		t.Run(sc.name, func(t *testing.T) {
			if !hasKindRecordedSetRanger(sc.db) {
				t.Fatalf("hasKindRecordedSetRanger must be true for %s", sc.name)
			}
			// Case D: never-recorded cust-c must be refused on RAM set.
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(sc.db, liveC, openMocks, lookup, extract); ok || got != nil {
				t.Fatalf("Case D on RAM set: expected refusal for cust-c, got (%v, %v)", got, ok)
			}
			// Rule 5c: learned mark on repeating body.customer must refuse cust-c.
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(sc.db, liveC, openMocks, fullSet, df, extract, nil, nil, nil); ok || got != nil {
				t.Fatalf("Rule 5c on RAM set: expected refusal for cust-c, got (%v, %v)", got, ok)
			}
			// Own equal cust-b is still served cleanly.
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(sc.db, liveB, openMocks, lookup, extract); !ok || got == nil || got.Name != "ram-t2-b" {
				t.Fatalf("own equal cust-b on RAM set: got (%v, %v), want ram-t2-b", got, ok)
			}
		})
	}
}

func TestCompleteSummaryMissingShape_RefusesAsWiringFault(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+919104414487")

	mkHTTP := func(name, url, cust string, markCust bool) *models.Mock {
		var noise map[string][]string
		if markCust {
			noise = map[string][]string{"body.customer": nil, "body.last4": nil}
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    url,
				},
				Metadata:     map[string]string{"customer": cust, "last4": "4539"},
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
		}
	}

	t.Run("own_staged_outside_ranged_set_must_not_refuse", func(t *testing.T) {
		// Mimics tests where ServeExactTest stages ownW1 outside dm
		// (SetRecordedOfKind holds only a background shape): ownW1 was never
		// visited by the whole-set range, so fm == nil must fall back to local
		// stats and MUST NOT refuse ownW1 when live carries a fresh unrecorded
		// app-made note/request ID.
		bgMock := mkHTTP("bg-only", "http://shop.local/bg", "bg-1", false)
		ownW1 := mkHTTP("own-w1", "http://shop.local/sms", "note-rec-1", true)

		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     998,
			allMocks:   []*models.Mock{bgMock},
			owned:      []*models.Mock{ownW1},
			ownMock:    map[string]bool{"own-w1": true},
			rangeWhole: true,
		}
		lookup := func(field, val string) bool {
			return field == "body.customer" && val == "note-rec-1"
		}
		liveFresh := []ClearIDEntry{
			{Field: "body.customer", Value: "note-live-fresh"},
			{Field: "body.last4", Value: "4487"},
		}

		// Case D must NOT refuse own-w1 (local single mock has no repeats).
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, []*models.Mock{ownW1}, lookup, extract)
		if !ok || got == nil || got.Name != "own-w1" {
			t.Fatalf("Case D own staged outside ranged set: got (%v, %v), want own-w1", got, ok)
		}
		// Rule 5 must NOT refuse own-w1 (local single mock has no repeats).
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, []*models.Mock{ownW1}, extract, df, nil)
		if rule5.RefusesField(ownW1, "body.customer", "note-rec-1", "note-live-fresh") {
			t.Fatalf("Rule 5 own staged outside ranged set: expected false (must not refuse), got true")
		}
	})

	t.Run("incomplete_missing_shape_never_refuses", func(t *testing.T) {
		// Same-PC closure factory producing two incompatible field sets on the
		// SAME mock that WAS visited by the whole-set range: missing shape
		// summary is treated as incomplete and never refuses.
		makeExtractor := func(includeExtra bool) func(*models.Mock) []ClearIDEntry {
			return func(m *models.Mock) []ClearIDEntry {
				out := []ClearIDEntry{
					{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
					{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
				}
				if includeExtra {
					out = append(out, ClearIDEntry{Field: "path.0", Value: "sms"})
				}
				return out
			}
		}
		extA := makeExtractor(true)
		extB := makeExtractor(false)

		smsMock := mkHTTP("ranged-sms", "http://shop.local/sms", "cust-b", true)
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     999,
			allMocks:   []*models.Mock{smsMock},
			owned:      []*models.Mock{smsMock},
			ownMock:    map[string]bool{"ranged-sms": true},
			rangeWhole: true,
		}
		// Warm cache with extA (visitedNames contains "ranged-sms").
		_ = NewLearnedMarkRule5Lookup(db, models.HTTP, []*models.Mock{smsMock}, extA, df, nil)

		lookup := func(field, val string) bool {
			return field == "body.customer" && val == "cust-b"
		}
		liveC := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-c"},
			{Field: "body.last4", Value: "4487"},
		}

		// Incomplete/missing shape summary never refuses.
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveC, []*models.Mock{smsMock}, lookup, extB); !ok || got == nil {
			t.Fatalf("Case D missing shape summary must not refuse, got (%v, %v)", got, ok)
		}
		rule5B := NewLearnedMarkRule5Lookup(db, models.HTTP, []*models.Mock{smsMock}, extB, df, nil)
		if rule5B.RefusesField(smsMock, "body.customer", "cust-b", "cust-c") {
			t.Fatalf("Rule 5 missing shape summary must not refuse, got true")
		}
	})
}
