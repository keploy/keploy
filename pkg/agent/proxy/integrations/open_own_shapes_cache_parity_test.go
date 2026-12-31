package integrations

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// parityOpenOwnStore is a concurrency-safe MockMemDb test double used to
// compare behavior with openOwnShapesCacheSlot enabled versus disabled while
// keeping every other ParserKeep slot identical.
type parityOpenOwnStore struct {
	MockMemDb
	refuseOpenOwnSlot bool

	mu          sync.Mutex
	setGen      uint64
	allMocks    []*models.Mock
	owned       []*models.Mock
	ownMock     map[string]bool
	outsideMock map[string]bool
	mapped      map[string]bool
	usedMock    map[string]bool
	keepStore   map[any]any
	restagedCBs map[any]func()
	windowStart time.Time
	windowEnd   time.Time
	outside     bool
	fakes       *mocknoise.DeliveredFakes
	inbound     *dynamicval.KnownSet

	keptOpenOwnKeep    atomic.Int64
	refusedOpenOwnKeep atomic.Int64
}

func newParityOpenOwnStore(refuseOpenOwn bool) *parityOpenOwnStore {
	return &parityOpenOwnStore{
		refuseOpenOwnSlot: refuseOpenOwn,
		ownMock:           map[string]bool{},
		outsideMock:       map[string]bool{},
		mapped:            map[string]bool{},
		usedMock:          map[string]bool{},
		keepStore:         map[any]any{},
		restagedCBs:       map[any]func(){},
	}
}

func (s *parityOpenOwnStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakes
}

func (s *parityOpenOwnStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbound, false
}

func (s *parityOpenOwnStore) CurrentTestWindow() (time.Time, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.windowStart, s.windowEnd
}

func (s *parityOpenOwnStore) IsOutsideTest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outside
}

func (s *parityOpenOwnStore) MappedToOtherTest(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mapped[name]
}

func (s *parityOpenOwnStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	if m == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outsideMock[m.Name]
}

func (s *parityOpenOwnStore) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ownMock[m.Name]
}

func (s *parityOpenOwnStore) IsOutsidePoolUsed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedMock[name]
}

func (s *parityOpenOwnStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := append([]*models.Mock(nil), s.owned...)
	return s.setGen, cp, true
}

func (s *parityOpenOwnStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGen
}

func (s *parityOpenOwnStore) Keep(slot any, mk func() any) (any, bool) {
	if _, isOwnSlot := slot.(openOwnShapesCacheSlot); isOwnSlot {
		if s.refuseOpenOwnSlot {
			s.refusedOpenOwnKeep.Add(1)
			return nil, false
		}
		s.keptOpenOwnKeep.Add(1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keepStore == nil {
		s.keepStore = make(map[any]any)
	}
	if v, ok := s.keepStore[slot]; ok {
		return v, true
	}
	v := mk()
	s.keepStore[slot] = v
	return v, true
}

func (s *parityOpenOwnStore) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restagedCBs == nil {
		s.restagedCBs = make(map[any]func())
	}
	s.restagedCBs[slot] = release
}

func (s *parityOpenOwnStore) RangeRecordedSetRequestsOnly(
	_ MockMemDb,
	kind models.Kind,
	visit func(name string, load func() (*models.Mock, error)) bool,
) (bool, error) {
	s.mu.Lock()
	mocks := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	for _, m := range mocks {
		if m == nil || (kind != "" && m.Kind != kind) {
			continue
		}
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}

func (s *parityOpenOwnStore) applyWindowState(
	owned []*models.Mock,
	ownMap map[string]bool,
	mapped map[string]bool,
	used map[string]bool,
	winStart time.Time,
	winEnd time.Time,
	outside bool,
) {
	s.mu.Lock()
	s.owned = append([]*models.Mock(nil), owned...)
	s.ownMock = cloneBoolMap(ownMap)
	s.mapped = cloneBoolMap(mapped)
	s.usedMock = cloneBoolMap(used)
	s.windowStart = winStart
	s.windowEnd = winEnd
	s.outside = outside
	s.mu.Unlock()
}

func (s *parityOpenOwnStore) triggerRestage(
	newGen uint64,
	all []*models.Mock,
	owned []*models.Mock,
	ownMap map[string]bool,
	outsideMap map[string]bool,
	mapped map[string]bool,
	winStart time.Time,
	winEnd time.Time,
	outside bool,
	fakes *mocknoise.DeliveredFakes,
) {
	s.mu.Lock()
	cbs := make([]func(), 0, len(s.restagedCBs))
	for _, fn := range s.restagedCBs {
		cbs = append(cbs, fn)
	}
	s.restagedCBs = make(map[any]func())
	s.setGen = newGen
	s.allMocks = append([]*models.Mock(nil), all...)
	s.owned = append([]*models.Mock(nil), owned...)
	s.ownMock = cloneBoolMap(ownMap)
	s.outsideMock = cloneBoolMap(outsideMap)
	s.mapped = cloneBoolMap(mapped)
	s.usedMock = map[string]bool{}
	s.windowStart = winStart
	s.windowEnd = winEnd
	s.outside = outside
	s.fakes = fakes
	s.mu.Unlock()

	for _, fn := range cbs {
		fn()
	}
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

type parityPayload struct {
	Customer string `json:"customer"`
	Region   string `json:"region"`
	Account  string `json:"account"`
	Tag      string `json:"tag"`
}

func makeParityHTTPMock(
	name string,
	endpoint string,
	at time.Time,
	p parityPayload,
	markFields ...string,
) *models.Mock {
	raw, _ := json.Marshal(p)
	var noise map[string][]string
	if len(markFields) > 0 {
		noise = make(map[string][]string, len(markFields))
		for _, f := range markFields {
			noise[f] = nil
		}
	}
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			Metadata: map[string]string{
				"customer": p.Customer,
				"region":   p.Region,
				"account":  p.Account,
				"tag":      p.Tag,
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097" + endpoint,
				Body:   string(raw),
			},
			ReqBodyNoise: noise,
		},
	}
}

func makeParityGRPCMock(
	name string,
	path string,
	at time.Time,
	p parityPayload,
	markFields ...string,
) *models.Mock {
	raw, _ := json.Marshal(p)
	var noise map[string][]string
	if len(markFields) > 0 {
		noise = make(map[string][]string, len(markFields))
		for _, f := range markFields {
			noise[f] = nil
		}
	}
	return &models.Mock{
		Name: name,
		Kind: models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			Metadata: map[string]string{
				"customer": p.Customer,
				"region":   p.Region,
				"account":  p.Account,
				"tag":      p.Tag,
			},
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders: map[string]string{":path": path},
				},
				Body: models.GrpcLengthPrefixedMessage{
					DecodedData: string(raw),
				},
			},
			ReqBodyNoise: noise,
		},
	}
}

func parityExtractPrimary(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	return []ClearIDEntry{
		{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
		{Field: "body.region", Value: m.Spec.Metadata["region"]},
		{Field: "body.tag", Value: m.Spec.Metadata["tag"]},
	}
}

func parityExtractAlternate(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	return []ClearIDEntry{
		{Field: "body.account", Value: m.Spec.Metadata["account"]},
		{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
	}
}

var (
	parityCachedExtracts   atomic.Int64
	parityUncachedExtracts atomic.Int64
)

func parityExtractPrimaryCached(m *models.Mock) []ClearIDEntry {
	parityCachedExtracts.Add(1)
	return parityExtractPrimary(m)
}

func parityExtractPrimaryUncached(m *models.Mock) []ClearIDEntry {
	parityUncachedExtracts.Add(1)
	return parityExtractPrimary(m)
}

func parityExtractAlternateCached(m *models.Mock) []ClearIDEntry {
	parityCachedExtracts.Add(1)
	return parityExtractAlternate(m)
}

func parityExtractAlternateUncached(m *models.Mock) []ClearIDEntry {
	parityUncachedExtracts.Add(1)
	return parityExtractAlternate(m)
}

// makeParityClosureExtractor returns closures sharing the same function PC
// while capturing different extraction logic so the 1-mock probe validation in
// openOwnShapesCache is exercised alongside distinct named extractors.
func makeParityClosureExtractor(includeRegion bool, counter *atomic.Int64) func(*models.Mock) []ClearIDEntry {
	return func(m *models.Mock) []ClearIDEntry {
		if counter != nil {
			counter.Add(1)
		}
		if m == nil {
			return nil
		}
		if includeRegion {
			return []ClearIDEntry{
				{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
				{Field: "body.region", Value: m.Spec.Metadata["region"]},
			}
		}
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.account", Value: m.Spec.Metadata["account"]},
		}
	}
}

type parityScenarioSet struct {
	all         []*models.Mock
	outsideMap  map[string]bool
	tests       []parityTestSlice
	grpcAll     []*models.Mock
	grpcTestOwn []*models.Mock
	grpcOwnMap  map[string]bool
	t0          time.Time
}

type parityTestSlice struct {
	name       string
	owned      []*models.Mock
	ownMap     map[string]bool
	mapped     map[string]bool
	winStarts  []time.Time // valid slide points: before earlier, after earlier, zero
	endpoint   string
	kind       models.Kind
	candidates []*models.Mock
}

func buildParityScenarioSet(rng *rand.Rand, genIdx int) parityScenarioSet {
	t0 := time.Date(2026, 12, 30, 6, genIdx, 0, 0, time.UTC)
	custPool := []string{"cust-alpha", "cust-beta", "cust-gamma", "cust-delta"}
	acctPool := []string{"acct-1001", "acct-2002", "acct-3003"}
	regPool := []string{"region-west", "region-east", "region-north"}
	endpoints := []string{"/orders", "/ledger"}

	all := make([]*models.Mock, 0, 48)
	outsideMap := map[string]bool{}

	// Earlier recordings before open test windows (enables Step 2 refusal when
	// windowStart is after t0+2s, and disables it when windowStart slides before t0).
	for i, ep := range endpoints {
		m := makeParityHTTPMock(
			fmt.Sprintf("g%d-early-%d", genIdx, i),
			ep,
			t0.Add(time.Duration(i+1)*time.Second),
			parityPayload{
				Customer: custPool[0],
				Region:   regPool[0],
				Account:  acctPool[0],
				Tag:      "masked-0202",
			},
			"body.customer",
		)
		all = append(all, m)
		outsideMap[m.Name] = true
	}

	// Test A: repeating multi-customer test (Step 2 refuses unseen when windowStart > t0+2s).
	testAOwn := make([]*models.Mock, 0, 12)
	testAMap := map[string]bool{}
	aCount := 6 + rng.Intn(6)
	for i := 0; i < aCount; i++ {
		cust := custPool[0]
		acct := acctPool[0]
		if i == aCount-1 || (i > 1 && rng.Intn(3) == 0) {
			cust = custPool[1]
			acct = acctPool[1]
		}
		ep := endpoints[0]
		if i%4 == 3 {
			ep = endpoints[1]
		}
		var marks []string
		if i%2 == 0 {
			marks = []string{"body.customer", "body.account"}
		}
		m := makeParityHTTPMock(
			fmt.Sprintf("g%d-ta-%02d", genIdx, i),
			ep,
			t0.Add(time.Duration(10+i)*time.Second),
			parityPayload{
				Customer: cust,
				Region:   regPool[i%len(regPool)],
				Account:  acct,
				Tag:      "masked-0202",
			},
			marks...,
		)
		testAOwn = append(testAOwn, m)
		testAMap[m.Name] = true
		all = append(all, m)
	}

	// Test B: single-customer test (Step 2 must NOT refuse unseen customer).
	testBOwn := make([]*models.Mock, 0, 5)
	testBMap := map[string]bool{}
	bCount := 2 + rng.Intn(4)
	for i := 0; i < bCount; i++ {
		m := makeParityHTTPMock(
			fmt.Sprintf("g%d-tb-%02d", genIdx, i),
			endpoints[0],
			t0.Add(time.Duration(30+i)*time.Second),
			parityPayload{
				Customer: custPool[0],
				Region:   regPool[0],
				Account:  acctPool[0],
				Tag:      "masked-0202",
			},
			"body.customer",
		)
		testBOwn = append(testBOwn, m)
		testBMap[m.Name] = true
		all = append(all, m)
	}

	// Test C: two distinct customers, each appearing only ONCE (no repeat -> Step 2 allows).
	testCOwn := make([]*models.Mock, 0, 2)
	testCMap := map[string]bool{}
	for i := 0; i < 2; i++ {
		m := makeParityHTTPMock(
			fmt.Sprintf("g%d-tc-%02d", genIdx, i),
			endpoints[0],
			t0.Add(time.Duration(45+i)*time.Second),
			parityPayload{
				Customer: custPool[i],
				Region:   regPool[i],
				Account:  acctPool[i],
				Tag:      "masked-0202",
			},
			"body.customer",
		)
		testCOwn = append(testCOwn, m)
		testCMap[m.Name] = true
		all = append(all, m)
	}

	// Test D: repeating multi-customer on /ledger endpoint with all timestamps after earlier.
	testDOwn := make([]*models.Mock, 0, 6)
	testDMap := map[string]bool{}
	for i := 0; i < 5; i++ {
		cust := custPool[0]
		acct := acctPool[0]
		if i >= 3 {
			cust = custPool[2]
			acct = acctPool[2]
		}
		m := makeParityHTTPMock(
			fmt.Sprintf("g%d-td-%02d", genIdx, i),
			endpoints[1],
			t0.Add(time.Duration(60+i)*time.Second),
			parityPayload{
				Customer: cust,
				Region:   regPool[i%len(regPool)],
				Account:  acct,
				Tag:      "masked-0202",
			},
			"body.customer", "body.account",
		)
		testDOwn = append(testDOwn, m)
		testDMap[m.Name] = true
		all = append(all, m)
	}

	// gRPC set on the same store to exercise kind separation in openOwnShapesCacheKey.
	grpcEarly := makeParityGRPCMock(
		fmt.Sprintf("g%d-grpc-early", genIdx),
		"/orders.Service/Create",
		t0.Add(1*time.Second),
		parityPayload{Customer: custPool[0], Region: regPool[0], Account: acctPool[0], Tag: "masked-0202"},
		"body.customer",
	)
	outsideMap[grpcEarly.Name] = true
	grpcOwn := make([]*models.Mock, 0, 4)
	grpcOwnMap := map[string]bool{}
	for i := 0; i < 4; i++ {
		cust := custPool[0]
		acct := acctPool[0]
		if i == 3 {
			cust = custPool[1]
			acct = acctPool[1]
		}
		m := makeParityGRPCMock(
			fmt.Sprintf("g%d-grpc-own-%d", genIdx, i),
			"/orders.Service/Create",
			t0.Add(time.Duration(20+i)*time.Second),
			parityPayload{Customer: cust, Region: regPool[i%2], Account: acct, Tag: "masked-0202"},
			"body.customer",
		)
		grpcOwn = append(grpcOwn, m)
		grpcOwnMap[m.Name] = true
	}
	grpcAll := append([]*models.Mock{grpcEarly}, grpcOwn...)
	all = append(all, grpcAll...)

	mappedFor := func(keep map[string]bool) map[string]bool {
		m := map[string]bool{}
		for _, rec := range all {
			if !outsideMap[rec.Name] && !keep[rec.Name] {
				m[rec.Name] = true
			}
		}
		return m
	}

	tests := []parityTestSlice{
		{
			name:   "testA_multi_repeat",
			owned:  testAOwn,
			ownMap: testAMap,
			mapped: mappedFor(testAMap),
			winStarts: []time.Time{
				t0.Add(9 * time.Second),  // after early -> Step 2 refuses
				t0.Add(-5 * time.Second), // before early -> Step 2 allows
				{},                       // zero explicit start -> derived from earliest own
			},
			endpoint:   endpoints[0],
			kind:       models.HTTP,
			candidates: testAOwn,
		},
		{
			name:   "testB_single_customer",
			owned:  testBOwn,
			ownMap: testBMap,
			mapped: mappedFor(testBMap),
			winStarts: []time.Time{
				t0.Add(29 * time.Second),
				t0.Add(-5 * time.Second),
				{},
			},
			endpoint:   endpoints[0],
			kind:       models.HTTP,
			candidates: testBOwn,
		},
		{
			name:   "testC_no_repeat",
			owned:  testCOwn,
			ownMap: testCMap,
			mapped: mappedFor(testCMap),
			winStarts: []time.Time{
				t0.Add(44 * time.Second),
				t0.Add(-5 * time.Second),
				{},
			},
			endpoint:   endpoints[0],
			kind:       models.HTTP,
			candidates: testCOwn,
		},
		{
			name:   "testD_ledger_repeat",
			owned:  testDOwn,
			ownMap: testDMap,
			mapped: mappedFor(testDMap),
			winStarts: []time.Time{
				t0.Add(59 * time.Second),
				t0.Add(-5 * time.Second),
				{},
			},
			endpoint:   endpoints[1],
			kind:       models.HTTP,
			candidates: testDOwn,
		},
		{
			name:   "testE_grpc_repeat",
			owned:  grpcOwn,
			ownMap: grpcOwnMap,
			mapped: mappedFor(grpcOwnMap),
			winStarts: []time.Time{
				t0.Add(19 * time.Second),
				t0.Add(-5 * time.Second),
				{},
			},
			endpoint:   "/orders.Service/Create",
			kind:       models.GRPC_EXPORT,
			candidates: grpcOwn,
		},
	}

	return parityScenarioSet{
		all:         all,
		outsideMap:  outsideMap,
		tests:       tests,
		grpcAll:     grpcAll,
		grpcTestOwn: grpcOwn,
		grpcOwnMap:  grpcOwnMap,
		t0:          t0,
	}
}

func parityMockName(m *models.Mock) string {
	if m == nil {
		return ""
	}
	return m.Name
}

func parityBuildRecordedIndex(mocks []*models.Mock, ext func(*models.Mock) []ClearIDEntry) map[ClearIDEntry]struct{} {
	idx := make(map[ClearIDEntry]struct{}, len(mocks)*3)
	for _, m := range mocks {
		if m == nil {
			continue
		}
		for _, e := range ext(m) {
			if e.Field != "" && e.Value != "" {
				idx[e] = struct{}{}
			}
		}
	}
	return idx
}

func TestOpenOwnShapesCache_RandomParity_CachedVsUncached(t *testing.T) {
	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddLiteral("masked-0202")

	liveCustomers := []string{
		"cust-alpha",
		"cust-beta",
		"cust-gamma",
		"cust-unseen-z1",
		"cust-unseen-z2",
	}
	liveAccounts := []string{
		"acct-1001",
		"acct-2002",
		"acct-3003",
		"acct-unseen-9999",
	}
	liveRegions := []string{"region-west", "region-east", "region-unseen"}

	var totalFallbackServed, totalFallbackRefused int
	var totalRule5Served, totalRule5Refused int
	var totalDirectRefused, totalDirectAllowed int

	parityCachedExtracts.Store(0)
	parityUncachedExtracts.Store(0)

	seeds := []int64{101, 202, 303, 404, 505}
	for _, seed := range seeds {
		rng := rand.New(rand.NewSource(seed))
		cached := newParityOpenOwnStore(false)
		uncached := newParityOpenOwnStore(true)

		var gen uint64 = 10
		curSet := buildParityScenarioSet(rng, int(gen))
		curTest := curSet.tests[0]
		curWin := curTest.winStarts[0]
		curOutside := false

		cached.triggerRestage(gen, curSet.all, curTest.owned, curTest.ownMap, curSet.outsideMap, curTest.mapped, curWin, curSet.t0.Add(2*time.Minute), curOutside, fakes)
		uncached.triggerRestage(gen, curSet.all, curTest.owned, curTest.ownMap, curSet.outsideMap, curTest.mapped, curWin, curSet.t0.Add(2*time.Minute), curOutside, fakes)

		// Pair of distinct named extractors (distinct extractorPC) plus same-PC
		// closures with different captures (tests 1-mock probe validation).
		extClosureRegionCached := makeParityClosureExtractor(true, &parityCachedExtracts)
		extClosureRegionUncached := makeParityClosureExtractor(true, &parityUncachedExtracts)
		extClosureAcctCached := makeParityClosureExtractor(false, &parityCachedExtracts)
		extClosureAcctUncached := makeParityClosureExtractor(false, &parityUncachedExtracts)

		type extPair struct {
			name   string
			cached func(*models.Mock) []ClearIDEntry
			unc    func(*models.Mock) []ClearIDEntry
			plain  func(*models.Mock) []ClearIDEntry
		}
		extractors := []extPair{
			{"primary", parityExtractPrimaryCached, parityExtractPrimaryUncached, parityExtractPrimary},
			{"alternate", parityExtractAlternateCached, parityExtractAlternateUncached, parityExtractAlternate},
			{"closure_region", extClosureRegionCached, extClosureRegionUncached, makeParityClosureExtractor(true, nil)},
			{"closure_account", extClosureAcctCached, extClosureAcctUncached, makeParityClosureExtractor(false, nil)},
		}

		for step := 0; step < 80; step++ {
			action := rng.Intn(100)
			switch {
			case action < 14:
				// Full restage: bump setGen, fire WhenRestaged, replace mocks.
				gen++
				curSet = buildParityScenarioSet(rng, int(gen))
				curTest = curSet.tests[rng.Intn(len(curSet.tests))]
				curWin = curTest.winStarts[rng.Intn(len(curTest.winStarts))]
				curOutside = rng.Intn(5) == 0
				cached.triggerRestage(gen, curSet.all, curTest.owned, curTest.ownMap, curSet.outsideMap, curTest.mapped, curWin, curSet.t0.Add(2*time.Minute), curOutside, fakes)
				uncached.triggerRestage(gen, curSet.all, curTest.owned, curTest.ownMap, curSet.outsideMap, curTest.mapped, curWin, curSet.t0.Add(2*time.Minute), curOutside, fakes)

			case action < 38:
				// Switch own list within the SAME setGen (test boundary without restage).
				curTest = curSet.tests[rng.Intn(len(curSet.tests))]
				curWin = curTest.winStarts[rng.Intn(len(curTest.winStarts))]
				curOutside = rng.Intn(5) == 0
				used := map[string]bool{}
				if len(curTest.owned) > 2 && rng.Intn(2) == 0 {
					used[curTest.owned[0].Name] = true
				}
				cached.applyWindowState(curTest.owned, curTest.ownMap, curTest.mapped, used, curWin, curSet.t0.Add(2*time.Minute), curOutside)
				uncached.applyWindowState(curTest.owned, curTest.ownMap, curTest.mapped, used, curWin, curSet.t0.Add(2*time.Minute), curOutside)

			case action < 58:
				// Window slide on the SAME own list and SAME setGen (exercises explicitStartNano).
				curWin = curTest.winStarts[rng.Intn(len(curTest.winStarts))]
				curOutside = rng.Intn(5) == 0
				cached.mu.Lock()
				used := cloneBoolMap(cached.usedMock)
				cached.mu.Unlock()
				cached.applyWindowState(curTest.owned, curTest.ownMap, curTest.mapped, used, curWin, curSet.t0.Add(2*time.Minute), curOutside)
				uncached.applyWindowState(curTest.owned, curTest.ownMap, curTest.mapped, used, curWin, curSet.t0.Add(2*time.Minute), curOutside)
			}

			// Pick extractor (named primary/alternate or same-PC closure pair).
			ep := extractors[rng.Intn(len(extractors))]

			// Build unused candidates matching curTest.kind (skip any marked used).
			cached.mu.Lock()
			usedSnap := cloneBoolMap(cached.usedMock)
			cached.mu.Unlock()
			unused := make([]*models.Mock, 0, len(curTest.candidates))
			for _, m := range curTest.candidates {
				if !usedSnap[m.Name] {
					unused = append(unused, m)
				}
			}
			if len(unused) == 0 {
				unused = append(unused, curTest.candidates...)
			}

			// Random live call values.
			liveCust := liveCustomers[rng.Intn(len(liveCustomers))]
			liveAcct := liveAccounts[rng.Intn(len(liveAccounts))]
			liveReg := liveRegions[rng.Intn(len(liveRegions))]
			var live []ClearIDEntry
			switch ep.name {
			case "primary":
				live = []ClearIDEntry{
					{Field: "body.customer", Value: liveCust},
					{Field: "body.region", Value: liveReg},
					{Field: "body.tag", Value: "masked-0202"},
				}
			case "alternate":
				live = []ClearIDEntry{
					{Field: "body.account", Value: liveAcct},
					{Field: "body.customer", Value: liveCust},
				}
			case "closure_region":
				live = []ClearIDEntry{
					{Field: "body.customer", Value: liveCust},
					{Field: "body.region", Value: liveReg},
				}
			case "closure_account":
				live = []ClearIDEntry{
					{Field: "body.customer", Value: liveCust},
					{Field: "body.account", Value: liveAcct},
				}
			}

			recIdx := parityBuildRecordedIndex(curSet.all, ep.plain)
			isRecorded := func(field, val string) bool {
				_, ok := recIdx[ClearIDEntry{Field: field, Value: val}]
				return ok
			}

			// 1) Masked shape fallback selection: compare recording name AND served/refused.
			gotC, okC := SelectOwnMaskedShapeFallbackWithJudge(cached, live, unused, isRecorded, ep.cached, nil)
			gotU, okU := SelectOwnMaskedShapeFallbackWithJudge(uncached, live, unused, isRecorded, ep.unc, nil)
			if okC != okU || parityMockName(gotC) != parityMockName(gotU) {
				t.Fatalf(
					"seed=%d step=%d gen=%d test=%s win=%v outside=%v ext=%s: SelectOwnMaskedShapeFallbackWithJudge mismatch: cached=(%q,%v) uncached=(%q,%v)",
					seed, step, gen, curTest.name, curWin, curOutside, ep.name,
					parityMockName(gotC), okC, parityMockName(gotU), okU,
				)
			}
			if okC {
				totalFallbackServed++
			} else {
				totalFallbackRefused++
			}

			// 2) Learned-mark Rule 5 precedence selection: compare recording name AND served/refused.
			selC, selOKC := SelectByLearnedMarkPrecedenceWithRule5(cached, live, unused, curSet.all, fakes, ep.cached, nil, nil, nil)
			selU, selOKU := SelectByLearnedMarkPrecedenceWithRule5(uncached, live, unused, curSet.all, fakes, ep.unc, nil, nil, nil)
			if selOKC != selOKU || parityMockName(selC) != parityMockName(selU) {
				t.Fatalf(
					"seed=%d step=%d gen=%d test=%s win=%v outside=%v ext=%s: SelectByLearnedMarkPrecedenceWithRule5 mismatch: cached=(%q,%v) uncached=(%q,%v)",
					seed, step, gen, curTest.name, curWin, curOutside, ep.name,
					parityMockName(selC), selOKC, parityMockName(selU), selOKU,
				)
			}
			if selOKC {
				totalRule5Served++
			} else {
				totalRule5Refused++
			}

			// 3) Direct LearnedMarkRule5Lookup.RefusesField check on a random candidate.
			cand := unused[rng.Intn(len(unused))]
			field := "body.customer"
			recVal := cand.Spec.Metadata["customer"]
			liveVal := liveCust
			if ep.name == "alternate" && rng.Intn(2) == 0 {
				field = "body.account"
				recVal = cand.Spec.Metadata["account"]
				liveVal = liveAcct
			}
			rC := NewLearnedMarkRule5Lookup(cached, curTest.kind, curSet.all, ep.cached, fakes, nil)
			rC.SetLiveEntries(live)
			refC := rC.RefusesField(cand, field, recVal, liveVal)

			rU := NewLearnedMarkRule5Lookup(uncached, curTest.kind, curSet.all, ep.unc, fakes, nil)
			rU.SetLiveEntries(live)
			refU := rU.RefusesField(cand, field, recVal, liveVal)

			if refC != refU {
				t.Fatalf(
					"seed=%d step=%d gen=%d test=%s win=%v outside=%v ext=%s cand=%s field=%s rec=%q live=%q: RefusesField mismatch: cached=%v uncached=%v",
					seed, step, gen, curTest.name, curWin, curOutside, ep.name,
					cand.Name, field, recVal, liveVal, refC, refU,
				)
			}
			if refC {
				totalDirectRefused++
			} else {
				totalDirectAllowed++
			}
		}

		if cached.keptOpenOwnKeep.Load() == 0 {
			t.Fatalf("seed=%d: cached store never kept openOwnShapesCacheSlot", seed)
		}
		if uncached.refusedOpenOwnKeep.Load() == 0 {
			t.Fatalf("seed=%d: uncached store never refused openOwnShapesCacheSlot", seed)
		}
	}

	// Prove test exercised non-trivial served AND refused outcomes on every path,
	// and that the cached store actually saved extractor work over the uncached store.
	if totalFallbackServed == 0 || totalFallbackRefused == 0 {
		t.Fatalf("non-trivial fallback coverage failed: served=%d refused=%d", totalFallbackServed, totalFallbackRefused)
	}
	if totalRule5Served == 0 || totalRule5Refused == 0 {
		t.Fatalf("non-trivial Rule 5 selection coverage failed: served=%d refused=%d", totalRule5Served, totalRule5Refused)
	}
	if totalDirectRefused == 0 || totalDirectAllowed == 0 {
		t.Fatalf("non-trivial direct RefusesField coverage failed: refused=%d allowed=%d", totalDirectRefused, totalDirectAllowed)
	}
	if parityCachedExtracts.Load() >= parityUncachedExtracts.Load() {
		t.Fatalf(
			"expected cached store to perform strictly fewer extractions than uncached store: cached=%d uncached=%d",
			parityCachedExtracts.Load(), parityUncachedExtracts.Load(),
		)
	}
}

func TestOpenOwnShapesCache_ConcurrentCallersAndRestages(t *testing.T) {
	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddLiteral("masked-0202")

	rng := rand.New(rand.NewSource(909))
	cached := newParityOpenOwnStore(false)
	uncached := newParityOpenOwnStore(true)

	var gen uint64 = 100
	set := buildParityScenarioSet(rng, int(gen))
	testA := set.tests[0]
	winAfterEarly := testA.winStarts[0]

	cached.triggerRestage(gen, set.all, testA.owned, testA.ownMap, set.outsideMap, testA.mapped, winAfterEarly, set.t0.Add(2*time.Minute), false, fakes)
	uncached.triggerRestage(gen, set.all, testA.owned, testA.ownMap, set.outsideMap, testA.mapped, winAfterEarly, set.t0.Add(2*time.Minute), false, fakes)

	recIdxPrimary := parityBuildRecordedIndex(set.all, parityExtractPrimary)
	isRecPrimary := func(field, val string) bool {
		_, ok := recIdxPrimary[ClearIDEntry{Field: field, Value: val}]
		return ok
	}
	recIdxAlt := parityBuildRecordedIndex(set.all, parityExtractAlternate)
	isRecAlt := func(field, val string) bool {
		_, ok := recIdxAlt[ClearIDEntry{Field: field, Value: val}]
		return ok
	}

	// Phase 1: 8 concurrent callers hitting cached vs uncached stores across two
	// extractors and multiple live calls on a steady snapshot; every goroutine
	// must get the exact same recording name and refusal on both stores.
	type query struct {
		useAlt  bool
		live    []ClearIDEntry
		candIdx int
		field   string
		liveVal string
	}
	queries := []query{
		{
			useAlt: false,
			live: []ClearIDEntry{
				{Field: "body.customer", Value: "cust-unseen-race"},
				{Field: "body.region", Value: "region-west"},
				{Field: "body.tag", Value: "masked-0202"},
			},
			candIdx: 0,
			field:   "body.customer",
			liveVal: "cust-unseen-race",
		},
		{
			useAlt: false,
			live: []ClearIDEntry{
				{Field: "body.customer", Value: "cust-alpha"},
				{Field: "body.region", Value: "region-west"},
				{Field: "body.tag", Value: "masked-0202"},
			},
			candIdx: 0,
			field:   "body.customer",
			liveVal: "cust-alpha",
		},
		{
			useAlt: true,
			live: []ClearIDEntry{
				{Field: "body.account", Value: "acct-unseen-race"},
				{Field: "body.customer", Value: "cust-unseen-race"},
			},
			candIdx: 0,
			field:   "body.account",
			liveVal: "acct-unseen-race",
		},
		{
			useAlt: true,
			live: []ClearIDEntry{
				{Field: "body.account", Value: "acct-2002"},
				{Field: "body.customer", Value: "cust-beta"},
			},
			candIdx: len(testA.owned) - 1,
			field:   "body.account",
			liveVal: "acct-2002",
		},
	}

	const workers = 8
	errCh := make(chan string, workers*4)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				q := queries[(workerID+i)%len(queries)]
				ext := parityExtractPrimary
				isRec := isRecPrimary
				if q.useAlt {
					ext = parityExtractAlternate
					isRec = isRecAlt
				}
				gotC, okC := SelectOwnMaskedShapeFallbackWithJudge(cached, q.live, testA.owned, isRec, ext, nil)
				gotU, okU := SelectOwnMaskedShapeFallbackWithJudge(uncached, q.live, testA.owned, isRec, ext, nil)
				if okC != okU || parityMockName(gotC) != parityMockName(gotU) {
					errCh <- fmt.Sprintf("worker=%d iter=%d fallback mismatch cached=(%q,%v) uncached=(%q,%v)",
						workerID, i, parityMockName(gotC), okC, parityMockName(gotU), okU)
					return
				}

				selC, selOKC := SelectByLearnedMarkPrecedenceWithRule5(cached, q.live, testA.owned, set.all, fakes, ext, nil, nil, nil)
				selU, selOKU := SelectByLearnedMarkPrecedenceWithRule5(uncached, q.live, testA.owned, set.all, fakes, ext, nil, nil, nil)
				if selOKC != selOKU || parityMockName(selC) != parityMockName(selU) {
					errCh <- fmt.Sprintf("worker=%d iter=%d rule5 mismatch cached=(%q,%v) uncached=(%q,%v)",
						workerID, i, parityMockName(selC), selOKC, parityMockName(selU), selOKU)
					return
				}

				cand := testA.owned[q.candIdx]
				recVal := cand.Spec.Metadata["customer"]
				if q.field == "body.account" {
					recVal = cand.Spec.Metadata["account"]
				}
				rC := NewLearnedMarkRule5Lookup(cached, models.HTTP, set.all, ext, fakes, nil)
				rC.SetLiveEntries(q.live)
				refC := rC.RefusesField(cand, q.field, recVal, q.liveVal)

				rU := NewLearnedMarkRule5Lookup(uncached, models.HTTP, set.all, ext, fakes, nil)
				rU.SetLiveEntries(q.live)
				refU := rU.RefusesField(cand, q.field, recVal, q.liveVal)
				if refC != refU {
					errCh <- fmt.Sprintf("worker=%d iter=%d RefusesField mismatch cached=%v uncached=%v",
						workerID, i, refC, refU)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	var errs []string
	for e := range errCh {
		errs = append(errs, e)
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		t.Fatalf("concurrent steady-state parity failed (%d errors); first: %s", len(errs), errs[0])
	}

	// Phase 2: concurrent callers racing with live window slides and restages
	// (tests openOwnShapesCache mutex + restageEpoch + WhenRestaged re-arm under -race).
	stop := make(chan struct{})
	var phase2Ops atomic.Int64
	var raceWG sync.WaitGroup
	for w := 0; w < workers; w++ {
		raceWG.Add(1)
		go func(workerID int) {
			defer raceWG.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				q := queries[(workerID+i)%len(queries)]
				ext := parityExtractPrimary
				if q.useAlt {
					ext = parityExtractAlternate
				}
				_, ownedSnap, _ := cached.OwnedRecordings()
				if len(ownedSnap) == 0 {
					continue
				}
				r := NewLearnedMarkRule5Lookup(cached, models.HTTP, ownedSnap, ext, fakes, nil)
				r.SetLiveEntries(q.live)
				cand := ownedSnap[0]
				_ = r.RefusesField(cand, q.field, cand.Spec.Metadata["customer"], q.liveVal)
				phase2Ops.Add(1)
			}
		}(w)
	}

	// Drive interleaved window slides and restages while callers are active,
	// waiting for worker lookups between rounds without wall-clock sleeps.
	for round := 0; round < 20; round++ {
		targetOps := phase2Ops.Load() + workers
		for phase2Ops.Load() < targetOps {
			runtime.Gosched()
		}
		if round%3 == 0 {
			gen++
			nextSet := buildParityScenarioSet(rng, int(gen))
			tSlice := nextSet.tests[round%2] // alternate multi-customer and single-customer HTTP tests
			wStart := tSlice.winStarts[round%len(tSlice.winStarts)]
			cached.triggerRestage(gen, nextSet.all, tSlice.owned, tSlice.ownMap, nextSet.outsideMap, tSlice.mapped, wStart, nextSet.t0.Add(2*time.Minute), false, fakes)
			uncached.triggerRestage(gen, nextSet.all, tSlice.owned, tSlice.ownMap, nextSet.outsideMap, tSlice.mapped, wStart, nextSet.t0.Add(2*time.Minute), false, fakes)
			set = nextSet
			testA = tSlice
		} else {
			tSlice := set.tests[round%2]
			wStart := tSlice.winStarts[round%len(tSlice.winStarts)]
			cached.applyWindowState(tSlice.owned, tSlice.ownMap, tSlice.mapped, map[string]bool{}, wStart, set.t0.Add(2*time.Minute), false)
			uncached.applyWindowState(tSlice.owned, tSlice.ownMap, tSlice.mapped, map[string]bool{}, wStart, set.t0.Add(2*time.Minute), false)
			testA = tSlice
		}
	}
	close(stop)
	raceWG.Wait()

	// After concurrent mutations settle, cached and uncached stores MUST still
	// agree identically on every query (no stale entry or dropped WhenRestaged).
	finalRecIdx := parityBuildRecordedIndex(set.all, parityExtractPrimary)
	finalIsRec := func(field, val string) bool {
		_, ok := finalRecIdx[ClearIDEntry{Field: field, Value: val}]
		return ok
	}
	finalRecIdxAlt := parityBuildRecordedIndex(set.all, parityExtractAlternate)
	finalIsRecAlt := func(field, val string) bool {
		_, ok := finalRecIdxAlt[ClearIDEntry{Field: field, Value: val}]
		return ok
	}
	for qi, q := range queries {
		ext := parityExtractPrimary
		isRec := finalIsRec
		if q.useAlt {
			ext = parityExtractAlternate
			isRec = finalIsRecAlt
		}
		gotC, okC := SelectOwnMaskedShapeFallbackWithJudge(cached, q.live, testA.owned, isRec, ext, nil)
		gotU, okU := SelectOwnMaskedShapeFallbackWithJudge(uncached, q.live, testA.owned, isRec, ext, nil)
		if okC != okU || parityMockName(gotC) != parityMockName(gotU) {
			t.Fatalf("post-restage parity mismatch q=%d: cached=(%q,%v) uncached=(%q,%v)",
				qi, parityMockName(gotC), okC, parityMockName(gotU), okU)
		}
		selC, selOKC := SelectByLearnedMarkPrecedenceWithRule5(cached, q.live, testA.owned, set.all, fakes, ext, nil, nil, nil)
		selU, selOKU := SelectByLearnedMarkPrecedenceWithRule5(uncached, q.live, testA.owned, set.all, fakes, ext, nil, nil, nil)
		if selOKC != selOKU || parityMockName(selC) != parityMockName(selU) {
			t.Fatalf("post-restage rule5 mismatch q=%d: cached=(%q,%v) uncached=(%q,%v)",
				qi, parityMockName(selC), selOKC, parityMockName(selU), selOKU)
		}
	}

	if cached.keptOpenOwnKeep.Load() == 0 || uncached.refusedOpenOwnKeep.Load() == 0 {
		t.Fatalf("expected cache slot activity: cachedKept=%d uncachedRefused=%d",
			cached.keptOpenOwnKeep.Load(), uncached.refusedOpenOwnKeep.Load())
	}
}
