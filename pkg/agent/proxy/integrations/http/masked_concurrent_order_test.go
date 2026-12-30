package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// concurrentMaskedMockDb is an atomic MockMemDb test double whose
// DeleteFilteredMock returns false when another goroutine has already claimed
// the mock (matching MockManager's single-winner claim semantics) and wires
// RecordedSetRequestsOnly + DeliveredPIIMaskedFakes + Keep.
type concurrentMaskedMockDb struct {
	mockMemDb
	mu        sync.Mutex
	filtered  []*models.Mock
	allMocks  []*models.Mock
	consumed  map[string]bool
	ownNames  map[string]bool
	fakes     *mocknoise.DeliveredFakes
	setGen    uint64
	keepStore map[any]any
	exactServ bool
}

func (db *concurrentMaskedMockDb) GetFilteredMocks() ([]*models.Mock, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := make([]*models.Mock, 0, len(db.filtered))
	for _, m := range db.filtered {
		if !db.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (db *concurrentMaskedMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return db.GetFilteredMocks()
}

func (db *concurrentMaskedMockDb) GetUnFilteredMocks() ([]*models.Mock, error)    { return nil, nil }
func (db *concurrentMaskedMockDb) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (db *concurrentMaskedMockDb) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (db *concurrentMaskedMockDb) UpdateUnFilteredMock(_, _ *models.Mock) bool    { return false }
func (db *concurrentMaskedMockDb) DeleteUnFilteredMock(_ models.Mock) bool        { return false }

func (db *concurrentMaskedMockDb) DeleteFilteredMock(m models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	if db.consumed[m.Name] {
		return false
	}
	db.consumed[m.Name] = true
	return true
}

func (db *concurrentMaskedMockDb) MarkMockAsUsed(m models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	if db.consumed[m.Name] {
		return false
	}
	db.consumed[m.Name] = true
	return true
}

func (db *concurrentMaskedMockDb) IsRecordingUsed(m *models.Mock) bool {
	if m == nil {
		return false
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.consumed[m.Name]
}

func (db *concurrentMaskedMockDb) ExactMatching() bool   { return true }
func (db *concurrentMaskedMockDb) ExactServing() bool    { return db.exactServ }
func (db *concurrentMaskedMockDb) IsOutsideTest() bool   { return false }
func (db *concurrentMaskedMockDb) ClaimOnce(string) bool { return true }
func (db *concurrentMaskedMockDb) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (db *concurrentMaskedMockDb) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return db.fakes
}
func (db *concurrentMaskedMockDb) MappedToOtherTest(name string) bool { return !db.ownNames[name] }
func (db *concurrentMaskedMockDb) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && db.ownNames[m.Name]
}
func (db *concurrentMaskedMockDb) OwnedByTest(m *models.Mock) (bool, bool) {
	return db.OwnedByOpenTest(m), true
}
func (db *concurrentMaskedMockDb) RecordedSetGen() uint64       { return db.setGen }
func (db *concurrentMaskedMockDb) WhenRestaged(_ any, _ func()) {}
func (db *concurrentMaskedMockDb) Keep(slot any, init func() any) (any, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.keepStore == nil {
		db.keepStore = make(map[any]any)
	}
	if v, ok := db.keepStore[slot]; ok {
		return v, true
	}
	v := init()
	db.keepStore[slot] = v
	return v, true
}

func (db *concurrentMaskedMockDb) RangeRecordedSetRequestsOnly(_ integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range db.allMocks {
		if m == nil || (kind != "" && m.Kind != kind) {
			continue
		}
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func (db *concurrentMaskedMockDb) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range db.allMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func (db *concurrentMaskedMockDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return db.RangeAllRecordedSetRequestsOnly(db, visit)
}

func TestHTTPMaskedConcurrent_AllSixOrdersAndAllThreeRecordedPositions(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	mkRec := func(name, cust, receipt string, ts time.Time, marked bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/sms",
					Header: map[string]string{
						"Host":         "127.0.0.1:8097",
						"Content-Type": "application/json",
					},
					Body: fmt.Sprintf(`{"customer":%q,"last4":"4539"}`, cust),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: nethttp.StatusOK,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       fmt.Sprintf(`{"receipt":%s}`, receipt),
				},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
				Consume:    models.ConsumeReuse,
			},
		}
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.last4": nil}
		}
		return m
	}

	mkLive := func(cust string) *req {
		body := []byte(fmt.Sprintf(`{"customer":%q,"last4":"0202"}`, cust))
		r, err := nethttp.NewRequest(nethttp.MethodPost, "http://127.0.0.1:8097/sms", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		r.Host = "127.0.0.1:8097"
		r.Header.Set("Host", "127.0.0.1:8097")
		r.Header.Set("Content-Type", "application/json")
		return &req{
			method: nethttp.MethodPost,
			url:    r.URL,
			header: r.Header,
			body:   body,
		}
	}

	type recLayout struct {
		name  string
		order [3]string // customer per recorded slot
	}
	layouts := []recLayout{
		{"B_first", [3]string{"cust-b", "cust-a", "cust-a"}},
		{"B_middle", [3]string{"cust-a", "cust-b", "cust-a"}},
		{"B_last", [3]string{"cust-a", "cust-a", "cust-b"}},
	}

	// All 6 permutations of the three callers (A1, A2, B).
	type callerSpec struct {
		label string
		cust  string
	}
	cA1 := callerSpec{"A1", "cust-a"}
	cA2 := callerSpec{"A2", "cust-a"}
	cB := callerSpec{"B", "cust-b"}
	sixOrders := [][3]callerSpec{
		{cA1, cA2, cB},
		{cA2, cA1, cB},
		{cA1, cB, cA2},
		{cA2, cB, cA1},
		{cB, cA1, cA2},
		{cB, cA2, cA1},
	}

	serveWithRetry := func(h *HTTP, ctx context.Context, in *req, db *concurrentMaskedMockDb) (*models.Mock, int, error) {
		for attempt := 1; attempt <= 8; attempt++ {
			pool, _ := db.GetFilteredMocks()
			n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
			served, diag, retry, err := h.strictServeKnown(ctx, in, pool, pool, db, n, true, false, false, true)
			if err != nil {
				return nil, attempt, err
			}
			if retry {
				continue
			}
			if served == nil {
				return nil, attempt, fmt.Errorf("refused on attempt %d diag=%+v", attempt, diag)
			}
			return served, attempt, nil
		}
		return nil, 8, fmt.Errorf("exceeded retry budget")
	}

	for _, exactServ := range []bool{false, true} {
		for _, marked := range []bool{false, true} {
			for _, lay := range layouts {
				for _, perm := range sixOrders {
					caseName := fmt.Sprintf("exact=%v/marked=%v/%s/%s_%s_%s",
						exactServ, marked, lay.name, perm[0].label, perm[1].label, perm[2].label)
					t.Run(caseName, func(t *testing.T) {
						h := New(zap.NewNop()).(*HTTP)
						df := mocknoise.NewDeliveredFakes()
						df.AddLiteral("+15550000202")
						var recs []*models.Mock
						ownNames := make(map[string]bool, 3)
						custOfMock := make(map[string]string, 3)
						for i, cust := range lay.order {
							rc := fmt.Sprintf("%d", 5004+i)
							nm := fmt.Sprintf("rec-%s-%s", cust, rc)
							m := mkRec(nm, cust, rc, t0.Add(time.Duration(i)*time.Millisecond), marked)
							recs = append(recs, m)
							ownNames[nm] = true
							custOfMock[nm] = cust
						}
						db := &concurrentMaskedMockDb{
							filtered:  recs,
							allMocks:  recs,
							ownNames:  ownNames,
							fakes:     df,
							setGen:    11,
							exactServ: exactServ,
						}
						ctx := context.WithValue(context.Background(), ownedKey{}, func(m *models.Mock) bool {
							return m != nil && ownNames[m.Name]
						})

						// Force all 3 callers to reach beforeClaimHook together on
						// their first attempt so both A callers contend on the same
						// A recording, then release them in exact perm order!
						var readyWg sync.WaitGroup
						readyWg.Add(3)
						gates := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
						doneGate := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}

						type res struct {
							label    string
							wantCust string
							mockName string
							attempts int
							err      error
						}
						results := make([]res, 3)
						var allWg sync.WaitGroup
						for idx, cs := range perm {
							allWg.Add(1)
							go func(slot int, sp callerSpec) {
								defer allWg.Done()
								firstHook := true
								callCtx := withBeforeClaimHook(ctx, func(_ *models.Mock) bool {
									if firstHook {
										firstHook = false
										readyWg.Done()
										<-gates[slot]
									}
									return true
								})
								sv, attempts, err := serveWithRetry(h, callCtx, mkLive(sp.cust), db)
								if firstHook {
									// Never reached beforeClaimHook (e.g. refused early).
									firstHook = false
									readyWg.Done()
								}
								close(doneGate[slot])
								nm := ""
								if sv != nil {
									nm = sv.Name
								}
								results[slot] = res{sp.label, sp.cust, nm, attempts, err}
							}(idx, cs)
						}

						readyWg.Wait()
						// Release in exact permutation order, waiting for each
						// slot to finish its claim/retry step before releasing next.
						for slot := 0; slot < 3; slot++ {
							close(gates[slot])
							if slot < 2 {
								// Let slot win its first claim before releasing next.
								time.Sleep(2 * time.Millisecond)
							}
						}
						allWg.Wait()

						seenMocks := make(map[string]string, 3)
						for _, r := range results {
							if r.err != nil {
								t.Fatalf("%s caller=%s(%s) failed after %d attempts: %v",
									caseName, r.label, r.wantCust, r.attempts, r.err)
							}
							if custOfMock[r.mockName] != r.wantCust {
								t.Fatalf("%s caller=%s(%s) got FOREIGN mock %s (owner=%s)!",
									caseName, r.label, r.wantCust, r.mockName, custOfMock[r.mockName])
							}
							if prev, dup := seenMocks[r.mockName]; dup {
								t.Fatalf("%s duplicate mock %s served to both %s and %s",
									caseName, r.mockName, prev, r.label)
							}
							seenMocks[r.mockName] = r.label
						}
					})
				}
			}
		}
	}
}
