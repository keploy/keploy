package http

import (
	"bytes"
	"context"
	nethttp "net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type custHostTestDb struct {
	*mockMemDb

	mu          sync.Mutex
	kept        map[any]any
	mocks       []*models.Mock
	allRecorded []*models.Mock
	used        map[string]bool
	ownNames    map[string]bool
	setGen      uint64
}

func newCustHostTestDb(own []*models.Mock, extraRecorded []*models.Mock) *custHostTestDb {
	ownNames := make(map[string]bool, len(own))
	all := make([]*models.Mock, 0, len(own)+len(extraRecorded))
	for _, m := range own {
		ownNames[m.Name] = true
		all = append(all, m)
	}
	all = append(all, extraRecorded...)
	return &custHostTestDb{
		mockMemDb: &mockMemDb{
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		mocks:       append([]*models.Mock(nil), own...),
		allRecorded: all,
		used:        make(map[string]bool),
		ownNames:    ownNames,
		setGen:      1,
	}
}

func (d *custHostTestDb) ExactServing() bool       { return true }
func (d *custHostTestDb) IsTestWindowActive() bool { return true }
func (d *custHostTestDb) HasFirstTestFired() bool  { return true }
func (d *custHostTestDb) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: true, FirstTestFired: true}
}
func (d *custHostTestDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return d.setGen, append([]*models.Mock(nil), d.mocks...), true
}

func (d *custHostTestDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.GetFilteredMocks()
}

func (d *custHostTestDb) GetFilteredMocks() ([]*models.Mock, error) {
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if !d.used[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *custHostTestDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return nil, nil
}

func (d *custHostTestDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return false }

func (d *custHostTestDb) DeleteFilteredMock(m models.Mock) bool {
	if d.used[m.Name] {
		return false
	}
	d.used[m.Name] = true
	return true
}

func (d *custHostTestDb) DeleteUnFilteredMock(_ models.Mock) bool { return false }

func (d *custHostTestDb) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (d *custHostTestDb) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (d *custHostTestDb) GetAllTestMocks() ([]*models.Mock, error) {
	return append([]*models.Mock(nil), d.mocks...), nil
}
func (d *custHostTestDb) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && d.ownNames[m.Name]
}
func (d *custHostTestDb) IsRecordingUsed(m *models.Mock) bool {
	return m != nil && d.used[m.Name]
}
func (d *custHostTestDb) MarkMockAsUsed(m models.Mock) bool {
	d.used[m.Name] = true
	return true
}
func (d *custHostTestDb) ClaimOnce(name string) bool {
	if name == "" || d.used[name] {
		return false
	}
	d.used[name] = true
	return true
}
func (d *custHostTestDb) Keep(key any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[key]; ok {
		return v, true
	}
	v := init()
	d.kept[key] = v
	return v, true
}
func (d *custHostTestDb) RecordedSetGen() uint64 { return d.setGen }
func (d *custHostTestDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range d.allRecorded {
		if m != nil && (kind == "" || m.Kind == kind) {
			mm := m
			if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
				return true, nil
			}
		}
	}
	return true, nil
}
func (d *custHostTestDb) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return nil }

var _ integrations.RecordedSetRanger = (*custHostTestDb)(nil)

func earlierCustHostCopy(m *models.Mock) *models.Mock {
	cp := *m
	cp.Name = "prev-" + m.Name
	cp.Spec.ReqTimestampMock = m.Spec.ReqTimestampMock.Add(-10 * time.Second)
	cp.Spec.ResTimestampMock = m.Spec.ResTimestampMock.Add(-10 * time.Second)
	return &cp
}

func newCustHostTestDbWithEarlier(own []*models.Mock) *custHostTestDb {
	var earlier []*models.Mock
	if len(own) > 0 {
		earlier = []*models.Mock{earlierCustHostCopy(own[0])}
	}
	return newCustHostTestDb(own, earlier)
}

func mkCustHostPostMock(name string, seq int, body, respBody string, reqBodyNoise map[string][]string) *models.Mock {
	t0 := time.Date(2026, 12, 30, 3, 0, 0, seq*int(time.Millisecond), time.UTC)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "POST",
				"lifetime":  "perTest",
				"destAddr":  "127.0.0.1:8097",
			},
			ReqBodyNoise:     reqBodyNoise,
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(nethttp.MethodPost),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097/sms",
				Header: map[string]string{
					"Host":         "127.0.0.1:8097",
					"Content-Type": "application/json",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
		},
		TestModeInfo: models.TestModeInfo{
			ID:         seq,
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func runCustHostMatch(t *testing.T, h *HTTP, db *custHostTestDb, body string) (*models.Mock, bool) {
	t.Helper()
	u, err := url.Parse("http://127.0.0.1:8097/sms")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{
			"Host":         {"127.0.0.1:8097"},
			"Content-Type": {"application/json"},
		},
		body: bytes.Clone([]byte(body)),
	}
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, false, false, true, true)
	if matchErr != nil {
		t.Fatalf("h.match(%s): %v", body, matchErr)
	}
	return served, ok
}

func TestHTTP_CustHost_FieldNameOnlyAsksRule5First(t *testing.T) {
	for _, tc := range []struct {
		name  string
		markA map[string][]string
		markB map[string][]string
	}{
		{
			name:  "custhost_no_mark_on_host",
			markA: nil,
			markB: nil,
		},
		{
			name:  "custhost_learned_mark_on_B",
			markA: nil,
			markB: map[string][]string{"body.host": nil},
		},
		{
			name:  "custhost_learned_mark_on_all",
			markA: map[string][]string{"body.host": nil},
			markB: map[string][]string{"body.host": nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &HTTP{Logger: zap.NewNop()}
			mA1 := mkCustHostPostMock("mock-a1", 1, `{"host":"cust-a.example.com"}`, `{"receipt":5001}`, tc.markA)
			mA2 := mkCustHostPostMock("mock-a2", 2, `{"host":"cust-a.example.com"}`, `{"receipt":5002}`, tc.markA)
			mB1 := mkCustHostPostMock("mock-b1", 3, `{"host":"cust-b.example.com"}`, `{"receipt":5003}`, tc.markB)
			db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

			// Stranger cust-c.example.com recorded nowhere MUST be refused and use up nothing.
			if sC, okC := runCustHostMatch(t, h, db, `{"host":"cust-c.example.com"}`); okC || sC != nil {
				t.Fatalf("stranger cust-c.example.com: got (%v, %v), want refused (false, nil)", okC, sC)
			}
			if len(db.used) != 0 {
				t.Fatalf("refused stranger cust-c.example.com must use up nothing, used=%v", db.used)
			}

			// All of A's and B's own calls MUST still be answered in order.
			s1, ok1 := runCustHostMatch(t, h, db, `{"host":"cust-a.example.com"}`)
			if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":5001}` {
				t.Fatalf("call 1 (cust-a): got (%v, %v), want 5001", ok1, s1)
			}
			s2, ok2 := runCustHostMatch(t, h, db, `{"host":"cust-a.example.com"}`)
			if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":5002}` {
				t.Fatalf("call 2 (cust-a): got (%v, %v), want 5002", ok2, s2)
			}
			s3, ok3 := runCustHostMatch(t, h, db, `{"host":"cust-b.example.com"}`)
			if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":5003}` {
				t.Fatalf("call 3 (cust-b): got (%v, %v), want 5003", ok3, s3)
			}
		})
	}

	t.Run("hostcust2_repeating_across_tests_c_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Open test holds A, A, B and an earlier test recorded A -> Step 2 (a)(b)(c)
		// refuses stranger cust-c.example.com without consuming any mock.
		mOwnA1 := mkCustHostPostMock("t13-a1", 1, `{"host":"cust-a.example.com"}`, `{"receipt":6001}`, nil)
		mOwnA2 := mkCustHostPostMock("t13-a2", 2, `{"host":"cust-a.example.com"}`, `{"receipt":6002}`, nil)
		mOwnB1 := mkCustHostPostMock("t13-b1", 3, `{"host":"cust-b.example.com"}`, `{"receipt":6003}`, nil)
		earlier := []*models.Mock{
			earlierCustHostCopy(mkCustHostPostMock("t1-a", 1, `{"host":"cust-a.example.com"}`, `{"receipt":5901}`, nil)),
			earlierCustHostCopy(mkCustHostPostMock("t2-b", 2, `{"host":"cust-b.example.com"}`, `{"receipt":5902}`, nil)),
		}
		db := newCustHostTestDb([]*models.Mock{mOwnA1, mOwnA2, mOwnB1}, earlier)

		if sC, okC := runCustHostMatch(t, h, db, `{"host":"cust-c.example.com"}`); okC || sC != nil {
			t.Fatalf("hostcust2 stranger cust-c.example.com: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused stranger must use up nothing, used=%v", db.used)
		}
	})

	t.Run("plain_single_word_repeating_customers_in_host_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("plain-a1", 1, `{"host":"alpha"}`, `{"receipt":6101}`, nil)
		mA2 := mkCustHostPostMock("plain-a2", 2, `{"host":"alpha"}`, `{"receipt":6102}`, nil)
		mB1 := mkCustHostPostMock("plain-b1", 3, `{"host":"beta"}`, `{"receipt":6103}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"host":"gamma"}`); okC || sC != nil {
			t.Fatalf("plain repeating host customer gamma: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused plain stranger must use up nothing, used=%v", db.used)
		}
	})

	t.Run("one_host_in_set_plus_new_host_live_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := mkCustHostPostMock("one-1", 1, `{"host":"prod-1.example.com"}`, `{"receipt":7001}`, nil)
		m2 := mkCustHostPostMock("one-2", 2, `{"host":"prod-1.example.com"}`, `{"receipt":7002}`, nil)
		db := newCustHostTestDb([]*models.Mock{m1, m2}, nil)

		s1, ok1 := runCustHostMatch(t, h, db, `{"host":"ci-box.example.com"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":7001}` {
			t.Fatalf("one host in set + new live host: got (%v, %v), want 7001", ok1, s1)
		}

		// Also plain single-word host (devbox -> builder) with 1 host in set.
		mp1 := mkCustHostPostMock("plain-one-1", 1, `{"host":"devbox"}`, `{"receipt":7011}`, nil)
		mp2 := mkCustHostPostMock("plain-one-2", 2, `{"host":"devbox"}`, `{"receipt":7012}`, nil)
		dbPlain := newCustHostTestDb([]*models.Mock{mp1, mp2}, nil)
		sp1, okP1 := runCustHostMatch(t, h, dbPlain, `{"host":"builder"}`)
		if !okP1 || sp1 == nil || sp1.Spec.HTTPResp.Body != `{"receipt":7011}` {
			t.Fatalf("one plain host in set + new live host: got (%v, %v), want 7011", okP1, sp1)
		}
	})

	t.Run("every_recording_another_host_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := mkCustHostPostMock("uniq-1", 1, `{"host":"host-1.example.com"}`, `{"receipt":7101}`, nil)
		m2 := mkCustHostPostMock("uniq-2", 2, `{"host":"host-2.example.com"}`, `{"receipt":7102}`, nil)
		m3 := mkCustHostPostMock("uniq-3", 3, `{"host":"host-3.example.com"}`, `{"receipt":7103}`, nil)
		db := newCustHostTestDb([]*models.Mock{m1, m2, m3}, nil)

		s1, ok1 := runCustHostMatch(t, h, db, `{"host":"host-9.example.com"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":7101}` {
			t.Fatalf("every recording distinct host + new live host: got (%v, %v), want 7101", ok1, s1)
		}
	})

	t.Run("repeating_k8s_pod_names_in_host_still_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Deployment pod names (-HASH-SUFFIX, K8s alphabet) repeating across set.
		m1 := mkCustHostPostMock("pod-1", 1, `{"host":"api-7c8d9f4b2b-x7k9p"}`, `{"receipt":7201}`, nil)
		m2 := mkCustHostPostMock("pod-2", 2, `{"host":"api-7c8d9f4b2b-x7k9p"}`, `{"receipt":7202}`, nil)
		m3 := mkCustHostPostMock("pod-3", 3, `{"host":"api-9d4f2b5c6h-m4n2q"}`, `{"receipt":7203}`, nil)
		db := newCustHostTestDb([]*models.Mock{m1, m2, m3}, nil)

		s1, ok1 := runCustHostMatch(t, h, db, `{"host":"api-5f6c7b8d9n-r8t4v"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":7201}` {
			t.Fatalf("repeating K8s Deployment pods + new pod: got (%v, %v), want 7201", ok1, s1)
		}

		// Single DaemonSet name in whole set + new live DaemonSet name -> answered via Rule 5 (one value in set).
		mdOne1 := mkCustHostPostMock("ds-one-1", 1, `{"host":"api-x7k9p"}`, `{"receipt":7211}`, nil)
		mdOne2 := mkCustHostPostMock("ds-one-2", 2, `{"host":"api-x7k9p"}`, `{"receipt":7212}`, nil)
		dbDSOne := newCustHostTestDb([]*models.Mock{mdOne1, mdOne2}, nil)
		sd1, okD1 := runCustHostMatch(t, h, dbDSOne, `{"host":"api-r8t4v"}`)
		if !okD1 || sd1 == nil || sd1.Spec.HTTPResp.Body != `{"receipt":7211}` {
			t.Fatalf("one DaemonSet pod in set + new live pod (Rule 5): got (%v, %v), want 7211", okD1, sd1)
		}

		// Single -SUFFIX forms are never excused by pod-name
		// matching when multiple distinct values repeat in the set.
		for _, tc := range []struct {
			name string
			a    string
			b    string
			live string
		}{
			{name: "cust_digits", a: "cust-24567", b: "cust-88888", live: "cust-45678"},
			{name: "cust_alnum", a: "cust-xk4f7", b: "cust-zz2b9", live: "cust-bc4d5"},
			{name: "req_digits", a: "req-99999", b: "req-24567", live: "req-88888"},
			{name: "multi_daemonset_refused", a: "api-x7k9p", b: "api-m4n2q", live: "api-r8t4v"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if httpValuesAreSamePrefixK8sPods(tc.a, tc.live) {
					t.Fatalf("%s: (%q, %q) must not match as K8s Deployment pod names", tc.name, tc.a, tc.live)
				}
				r1 := mkCustHostPostMock("s-1", 1, `{"host":"`+tc.a+`"}`, `{"receipt":7221}`, nil)
				r2 := mkCustHostPostMock("s-2", 2, `{"host":"`+tc.a+`"}`, `{"receipt":7222}`, nil)
				r3 := mkCustHostPostMock("s-3", 3, `{"host":"`+tc.b+`"}`, `{"receipt":7223}`, nil)
				dbRef := newCustHostTestDbWithEarlier([]*models.Mock{r1, r2, r3})
				if sGot, okGot := runCustHostMatch(t, h, dbRef, `{"host":"`+tc.live+`"}`); okGot || sGot != nil {
					t.Fatalf("%s: stranger %q must be refused, got (%v, %v)", tc.name, tc.live, okGot, sGot)
				}
				if len(dbRef.used) != 0 {
					t.Fatalf("%s: refused stranger must use up nothing, used=%v", tc.name, dbRef.used)
				}
			})
		}
	})

	t.Run("non_entity_ephemeral_name_only_asks_rule5", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("eph-a1", 1, `{"nonce":"cust-a.example.com"}`, `{"receipt":7301}`, nil)
		mA2 := mkCustHostPostMock("eph-a2", 2, `{"nonce":"cust-a.example.com"}`, `{"receipt":7302}`, nil)
		mB1 := mkCustHostPostMock("eph-b1", 3, `{"nonce":"cust-b.example.com"}`, `{"receipt":7303}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"nonce":"cust-c.example.com"}`); okC || sC != nil {
			t.Fatalf("repeating customer values in body.nonce: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused stranger in body.nonce must use up nothing, used=%v", db.used)
		}

		// One single value in set + new live value -> allowed.
		mOne1 := mkCustHostPostMock("eph-one-1", 1, `{"nonce":"only-one.example.com"}`, `{"receipt":7311}`, nil)
		mOne2 := mkCustHostPostMock("eph-one-2", 2, `{"nonce":"only-one.example.com"}`, `{"receipt":7312}`, nil)
		dbOne := newCustHostTestDb([]*models.Mock{mOne1, mOne2}, nil)
		s1, ok1 := runCustHostMatch(t, h, dbOne, `{"nonce":"brand-new.example.com"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":7311}` {
			t.Fatalf("single value in body.nonce + new live value: got (%v, %v), want 7311", ok1, s1)
		}
	})

	t.Run("custhost_with_learned_reqid_mark_c_refused_own_a_and_b_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		reqNoise := map[string][]string{"body.request_id": nil}
		mA1 := mkCustHostPostMock("req-a1", 1, `{"host":"cust-a.example.com","request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":7401}`, reqNoise)
		mA2 := mkCustHostPostMock("req-a2", 2, `{"host":"cust-a.example.com","request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":7402}`, reqNoise)
		mB1 := mkCustHostPostMock("req-b1", 3, `{"host":"cust-b.example.com","request_id":"33333333-3333-4333-8333-333333333333"}`, `{"receipt":7403}`, reqNoise)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"host":"cust-c.example.com","request_id":"44444444-4444-4444-8444-444444444444"}`); okC || sC != nil {
			t.Fatalf("custhost+reqid stranger cust-c: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("custhost+reqid refused stranger must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runCustHostMatch(t, h, db, `{"host":"cust-a.example.com","request_id":"55555555-5555-4555-8555-555555555555"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":7401}` {
			t.Fatalf("custhost+reqid A1: got (%v, %v), want 7401", ok1, s1)
		}
		s2, ok2 := runCustHostMatch(t, h, db, `{"host":"cust-a.example.com","request_id":"66666666-6666-4666-8666-666666666666"}`)
		if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":7402}` {
			t.Fatalf("custhost+reqid A2: got (%v, %v), want 7402", ok2, s2)
		}
		s3, ok3 := runCustHostMatch(t, h, db, `{"host":"cust-b.example.com","request_id":"77777777-7777-4777-8777-777777777777"}`)
		if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":7403}` {
			t.Fatalf("custhost+reqid B1: got (%v, %v), want 7403", ok3, s3)
		}
	})

	_ = integrations.ExactServing
}
