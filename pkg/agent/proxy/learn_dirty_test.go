package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type testLearnDirtyJSONAdapter struct {
	mocknoise.JSONDiffer
}

func (testLearnDirtyJSONAdapter) RecordedBody(m *models.Mock) ([]byte, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, false
	}
	return []byte(m.Spec.HTTPReq.Body), true
}

func (testLearnDirtyJSONAdapter) StoredNoise(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	return m.Spec.ReqBodyNoise
}

func (testLearnDirtyJSONAdapter) SetLearnedNoise(m *models.Mock, merged map[string][]string) {
	if m != nil {
		m.Spec.ReqBodyNoise = merged
	}
}

func (testLearnDirtyJSONAdapter) RecordedValueIsNoise(*models.Mock) func(string) bool {
	return nil
}

func newTestHTTPMock(name, method, url string, lifetime models.Lifetime) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		TestModeInfo: models.TestModeInfo{
			Lifetime:   lifetime,
			IsFiltered: lifetime == models.LifetimePerTest,
		},
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: models.Method(method), URL: url},
		},
	}
}

// TestLearnWindowDirty_InFlightRefusalStopsErrorPathLearning proves:
//  1. A non-background refusal in an open test immediately sets
//     IsLearnWindowDirty(db)=true in-flight so EvaluateLearnGuard returns
//     DenyTestDirty (preventing an error-path write such as status=failed from
//     learning onto status=paid).
//  2. Starting the next open test or pause resets the flag cleanly.
//  3. A never-recorded background poll refused before test 1 does NOT dirty an
//     open test.
//  4. Pause refusals are NEVER excused as background and retroactively strip
//     auto-learned marks from earlier calls in the same pause.
//  5. If a shape was observed ONLY between tests (not before test 1) or carries
//     a background hint, and the open test owns per-test recordings of that
//     shape, a refusal STILL dirties the open test.
//  6. Bare verb-only shapes (e.g. redis GET without key prefix) return "" and
//     fail closed; wrapped ParserErrors are unwrapped via errors.As.
//  7. Proxy.SendError updates the dirty flag synchronously before returning.
func TestLearnWindowDirty_InFlightRefusalStopsErrorPathLearning(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	now := time.Now()
	t1Start := now.Add(-10 * time.Second)
	t1End := now.Add(-5 * time.Second)

	// 1. Background poll fires at app start / before test 1 and is refused.
	pollKey := models.BackgroundShapeKey("http", "", "", "GET /internal/health-poll [path tag #111122223333]")
	if pollKey != "http|get /internal/health-poll" {
		t.Fatalf("expected canonical HTTP BackgroundShapeKey without path tag, got %q", pollKey)
	}
	mm.NoteRefusedCallShape(pollKey, false)
	if !mm.IsKnownBackgroundShape(pollKey) {
		t.Fatalf("expected poll shape %q to be recorded as known background", pollKey)
	}
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("pre-test-1 background poll refusal must not leave dirty flag set")
	}

	// 2. Open test 1 owns GET /payments/123 (NOT /internal/health-poll).
	t1Own := newTestHTTPMock("t1-pay-read", "GET", "/payments/123", models.LifetimePerTest)
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, nil, t1Start, t1End)
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("fresh open test window must start clean")
	}

	// 3. Never-recorded 500ms background poll fires during test 1 and is refused:
	// MUST BE EXCUSED so test 1 stays clean and learns normally.
	mm.NoteRefusedCallShape(pollKey, false)
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("known background poll refusal during open test must not dirty test")
	}

	// 4. Recorded outside-test (session/background) mock shape is also excused.
	metricsMock := newTestHTTPMock("bg-metrics", "POST", "/metrics/flush", models.LifetimeSession)
	mm.RegisterRecordedBackgroundMocks([]*models.Mock{metricsMock})
	metricsKey := models.BackgroundShapeKey("http", "", "", "POST /metrics/flush")
	mm.NoteRefusedCallShape(metricsKey, false)
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("recorded outside-test mock shape refusal must not dirty open test")
	}

	// 5. Business read GET /payments/999 is refused during test 1:
	// MUST IMMEDIATELY dirty test 1 in-flight!
	payKey := models.BackgroundShapeKey("http", "", "", "GET /payments/999")
	mm.NoteRefusedCallShape(payKey, false)
	if !integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("non-background refusal during open test must immediately set dirty flag")
	}

	// Verify EvaluateLearnGuard immediately denies with DenyTestDirty.
	eng := mocknoise.New(testLearnDirtyJSONAdapter{}, true, false)
	recMock := &models.Mock{
		Name: "m-pay-write",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t1Start.Add(time.Second),
			HTTPReq:          &models.HTTPReq{Body: `{"status":"paid"}`},
		},
	}
	dec := mocknoise.EvaluateLearnGuard(mocknoise.LearnGuardRequest{
		Engine:    eng,
		Kind:      models.HTTP,
		Scope:     mocknoise.ScopeOpenTest,
		TestDirty: integrations.IsLearnWindowDirty(mm),
		LiveBody:  []byte(`{"status":"failed"}`),
		Origin: dynamicval.Options{
			IsKnownValueAt: func(string, time.Time) bool { return false },
		},
		Candidates: []mocknoise.LearnCandidate{{
			Mock:         recMock,
			RecordedBody: []byte(`{"status":"paid"}`),
		}},
	})
	if dec.Allowed || dec.Reason != mocknoise.DenyTestDirty {
		t.Fatalf("dirty test must deny learning with %s; got %+v", mocknoise.DenyTestDirty, dec)
	}

	// 6. Close test 1 -> pause starts clean; pause call 1 learns a mark, then
	// pause call 2 is refused -> pause refusal is NEVER excused as background
	// AND retroactively strips call 1's auto-learned mark!
	mm.CloseActiveTestWindow()
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("new pause after CloseActiveTestWindow must start clean")
	}
	_ = mm.recordConsume(models.MockState{
		Name:             "m-pause-call1",
		Kind:             models.HTTP,
		ReqBodyNoise:     map[string][]string{"body.region": {}},
		AutoLearnedNoise: "body.region",
	}, 0, true)
	mm.NoteRefusedCallShape(pollKey, true)
	if !integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("pause refusal must never be excused as background")
	}
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == "m-pause-call1" && (len(st.ReqBodyNoise) > 0 || st.AutoLearnedNoise != "") {
			t.Fatalf("dirty pause refusal must retroactively strip call 1 auto-learned marks; got %+v", st)
		}
	}

	// 7. Between-test call on GET /orders/456 (AFTER test 1, NOT before test 1):
	// open test 2 owns GET /orders/123 -> refusal of GET /orders/789 MUST STILL
	// dirty test 2 even with isBackgroundHint=true.
	ordersKey := models.BackgroundShapeKey("http", "", "", "GET /orders/456")
	mm.NoteRefusedCallShape(ordersKey, false) // pause after test 1 -> knownBgShapes ONLY (not startupBgShapes)
	t2Own := newTestHTTPMock("t2-orders-read", "GET", "/orders/123", models.LifetimePerTest)
	mm.SetMocksWithWindow([]*models.Mock{t2Own}, nil, t1End.Add(6*time.Second), t1End.Add(10*time.Second))
	if integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("test 2 must start clean")
	}
	mm.NoteRefusedCallShape(models.BackgroundShapeKey("http", "", "", "GET /orders/789"), true)
	if !integrations.IsLearnWindowDirty(mm) {
		t.Fatalf("between-test shape owned by open test must ALWAYS dirty test (even with background hint)")
	}

	// 8. Verb-only non-path protocol shapes must return "" and fail closed.
	if got := models.BackgroundShapeKey("redis", "", "GET", "GET"); got != "" {
		t.Fatalf("verb-only redis GET must return empty key, got %q", got)
	}
	bgRedis := models.BackgroundShapeKey("redis", "", "GET", "GET internal:poll:98")
	bizRedis := models.BackgroundShapeKey("redis", "", "GET", "GET customer:66666")
	if bgRedis == "" || bizRedis == "" || bgRedis == bizRedis {
		t.Fatalf("expected distinct target-bearing redis keys, got bg=%q biz=%q", bgRedis, bizRedis)
	}

	// 9. Wrapped ParserError is extracted via errors.As in missBackgroundShapeKey.
	wrapped := fmt.Errorf("wrapped: %w", models.ParserError{
		ParserErrorType: models.ErrMockNotFound,
		MismatchReport: &models.MockMismatchReport{
			Protocol:      "http",
			ActualSummary: "GET http://svc.local:8080/orders/999?x=1 [path tag #deadbeef1234]",
		},
	})
	wKey, wHint := missBackgroundShapeKey(wrapped)
	if wKey != "http|svc.local:8080|get /orders/{}" || wHint {
		t.Fatalf("wrapped ParserError expected key=http|svc.local:8080|get /orders/{} hint=false; got key=%q hint=%v", wKey, wHint)
	}
}

// TestProxy_BackgroundPollAndUnexcusedRefusal drives all three background-poll
// modes (never recorded, recorded outside tests only, recorded both outside and
// inside tests) plus the refused-business-read failure mode through real
// Proxy.SendError + MockManager + EvaluateLearnGuard with per-call path tags.
func TestProxy_BackgroundPollAndUnexcusedRefusal(t *testing.T) {
	now := time.Now()
	t1Start := now.Add(-10 * time.Second)
	t1End := now.Add(-5 * time.Second)

	newProxyWithMM := func() (*Proxy, *MockManager) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		p := &Proxy{
			logger:      zap.NewNop(),
			mockManager: mm,
			errChannel:  make(chan error, 32),
		}
		return p, mm
	}

	mkHTTPMiss := func(tag string) error {
		return models.ParserError{
			ParserErrorType: models.ErrMockNotFound,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /customers/99 [path tag #%s]", tag),
			},
		}
	}

	tryLearnRegion := func(mm *MockManager, liveVal string) mocknoise.LearnDecision {
		eng := mocknoise.New(testLearnDirtyJSONAdapter{}, true, false)
		rec := &models.Mock{
			Name: "m-write-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t1Start.Add(time.Second),
				HTTPReq:          &models.HTTPReq{Body: `{"region":"eu"}`},
			},
		}
		return mocknoise.EvaluateLearnGuard(mocknoise.LearnGuardRequest{
			Engine:    eng,
			Kind:      models.HTTP,
			Scope:     mocknoise.ScopeOpenTest,
			TestDirty: integrations.IsLearnWindowDirty(mm),
			LiveBody:  []byte(fmt.Sprintf(`{"region":%q}`, liveVal)),
			Origin: dynamicval.Options{
				IsKnownValueAt: func(string, time.Time) bool { return false },
			},
			Candidates: []mocknoise.LearnCandidate{{
				Mock:         rec,
				RecordedBody: []byte(`{"region":"eu"}`),
			}},
		})
	}

	t.Run("never_recorded_background_poll_refused_before_test_1_and_in_test_learns", func(t *testing.T) {
		p, mm := newProxyWithMM()
		// Before test 1: background poll refused with path tag #aaaa11112222.
		p.SendError(mkHTTPMiss("aaaa11112222"))
		// Open test 1 owns its own GET /customers/1?field=gate.
		t1Read := newTestHTTPMock("t1-read", "GET", "/customers/1?field=gate", models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{t1Read}, nil, t1Start, t1End)
		// Inside test 1: background poll refused with DIFFERENT path tag #bbbb33334444.
		p.SendError(mkHTTPMiss("bbbb33334444"))
		if integrations.IsLearnWindowDirty(mm) {
			t.Fatalf("background poll refused before test 1 must stay excused inside test 1")
		}
		if dec := tryLearnRegion(mm, "us"); !dec.Allowed {
			t.Fatalf("expected open test to learn region cleanly; got %+v", dec)
		}
	})

	t.Run("outside_only_background_poll_answered_before_test_1_and_refused_in_test_learns", func(t *testing.T) {
		p, mm := newProxyWithMM()
		bgStartup := newTestHTTPMock("bg-98", "GET", "/customers/98?field=gate", models.LifetimeSession)
		mm.SetUnFilteredMocks([]*models.Mock{bgStartup})
		// Before test 1: startup background poll answered by bg-98 (consumed before test 1).
		_ = mm.recordConsume(models.MockState{Name: "bg-98", Kind: models.HTTP}, 0, true)
		// Open test 1 owns GET /customers/1?field=gate.
		t1Read := newTestHTTPMock("t1-read", "GET", "/customers/1?field=gate", models.LifetimePerTest)
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{t1Read}, t1Start, t1End) {
			t.Fatalf("SetFilteredMocksWithWindow unexpectedly returned false")
		}
		// Inside test 1: background poll for customer 99 refused.
		p.SendError(mkHTTPMiss("cccc55556666"))
		if integrations.IsLearnWindowDirty(mm) {
			t.Fatalf("outside-recorded background poll active before test 1 must stay excused inside test 1")
		}
		if dec := tryLearnRegion(mm, "us"); !dec.Allowed {
			t.Fatalf("expected open test to learn region cleanly; got %+v", dec)
		}
	})

	t.Run("both_outside_and_in_test_background_poll_learns", func(t *testing.T) {
		p, mm := newProxyWithMM()
		bgStartup := newTestHTTPMock("bg-98-start", "GET", "/customers/98?field=gate", models.LifetimeSession)
		mm.SetUnFilteredMocks([]*models.Mock{bgStartup})
		_ = mm.recordConsume(models.MockState{Name: "bg-98-start", Kind: models.HTTP}, 0, true)
		// Open test 1 owns BOTH business read AND a recorded background poll during test 1.
		t1Read := newTestHTTPMock("t1-read", "GET", "/customers/1?field=gate", models.LifetimePerTest)
		t1BG := newTestHTTPMock("t1-bg-98", "GET", "/customers/98?field=gate", models.LifetimePerTest)
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{t1Read, t1BG}, t1Start, t1End) {
			t.Fatalf("SetFilteredMocksWithWindow unexpectedly returned false")
		}
		// Inside test 1: background poll for customer 99 refused.
		p.SendError(mkHTTPMiss("dddd77778888"))
		if integrations.IsLearnWindowDirty(mm) {
			t.Fatalf("continuous background poll active before test 1 must stay excused even when also recorded inside tests")
		}
		if dec := tryLearnRegion(mm, "us"); !dec.Allowed {
			t.Fatalf("expected open test to learn region cleanly; got %+v", dec)
		}
	})

	t.Run("refused_business_read_with_zero_pre_test_1_activity_blocks_learning_immediately", func(t *testing.T) {
		p, mm := newProxyWithMM()
		// Zero calls before test 1; test 5 owns GET /customers/5?field=gate.
		t5Read := newTestHTTPMock("t5-read", "GET", "/customers/5?field=gate", models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{t5Read}, nil, t1Start, t1End)
		// During test 5: unexpected read GET /customers/99 refused -> MUST synchronously dirty test 5!
		p.SendError(mkHTTPMiss("eeee99990000"))
		if !integrations.IsLearnWindowDirty(mm) {
			t.Fatalf("refused read with no pre-test-1 background activity must synchronously dirty test 5")
		}
		if dec := tryLearnRegion(mm, "failed"); dec.Allowed || dec.Reason != mocknoise.DenyTestDirty {
			t.Fatalf("dirty test 5 must deny error-path write with %s; got %+v", mocknoise.DenyTestDirty, dec)
		}
	})
}

// TestLearnDirty_ShapeKeyMiddleDiffNilAnd200CallersRace covers shape-key
// separation when inputs differ only in the middle, nil/empty/single-kind
// edge cases, and 200 concurrent callers under -race through Proxy.SendError
// and MockManager entry points.
func TestLearnDirty_ShapeKeyMiddleDiffNilAnd200CallersRace(t *testing.T) {
	// Middle-segment differentiation: two shapes differing only in the middle
	// segment must never collide.
	k1 := models.BackgroundShapeKey("http", "", "", "GET /v1/users/123/profile")
	k2 := models.BackgroundShapeKey("http", "", "", "GET /v1/orders/123/profile")
	k3 := models.BackgroundShapeKey("http", "", "", "GET /v1/users/999/settings")
	if k1 == "" || k2 == "" || k3 == "" || k1 == k2 || k1 == k3 || k2 == k3 {
		t.Fatalf("middle/tail diffs must produce distinct keys: k1=%q k2=%q k3=%q", k1, k2, k3)
	}

	// Nil receiver, empty sets, nil elements, and single-kind set must not panic.
	var nilMM *MockManager
	if nilMM.IsLearnWindowDirty() || nilMM.IsKnownBackgroundShape(k1) {
		t.Fatalf("nil MockManager must return false")
	}
	nilMM.NoteLearnWindowDirty()
	nilMM.ResetLearnWindowDirty(nil)
	nilMM.ResetLearnSession()
	nilMM.NoteBackgroundShape(k1)
	nilMM.NoteStartupBackgroundShape(k1)
	nilMM.RegisterStartupBackgroundMocks(nil)
	nilMM.RegisterRecordedBackgroundMocks([]*models.Mock{nil})
	nilMM.NoteRefusedCallShape("", false)

	// 200 concurrent callers through Proxy.SendError + MockManager entry points.
	mm := NewMockManager(nil, nil, zap.NewNop())
	p := &Proxy{
		logger:      zap.NewNop(),
		mockManager: mm,
		errChannel:  make(chan error, 512),
	}

	// Drain errChannel so SendError never blocks during 200-caller race test.
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range p.errChannel {
		}
	}()

	now := time.Now()
	startupMock := newTestHTTPMock("bg-startup", "GET", "/v1/health/1", models.LifetimeSession)
	mm.RegisterStartupBackgroundMocks([]*models.Mock{startupMock})
	mm.RegisterRecordedBackgroundMocks([]*models.Mock{startupMock, nil})
	mm.SetMocksWithWindow([]*models.Mock{
		newTestHTTPMock("own-1", "GET", "/v1/users/1/profile", models.LifetimePerTest),
	}, []*models.Mock{startupMock}, now.Add(-5*time.Second), now)

	var wg sync.WaitGroup
	const callers = 200
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			switch id % 5 {
			case 0:
				p.SendError(models.ParserError{
					ParserErrorType: models.ErrMockNotFound,
					MismatchReport: &models.MockMismatchReport{
						Protocol:      "http",
						ActualSummary: fmt.Sprintf("GET /v1/health/%d [path tag #%012x]", id, id),
					},
				})
			case 1:
				p.SendError(models.ParserError{
					ParserErrorType: models.ErrMockNotFound,
					MismatchReport: &models.MockMismatchReport{
						Protocol:      "http",
						ActualSummary: fmt.Sprintf("GET /v1/orders/%d/profile", id),
					},
				})
			case 2:
				_ = mm.recordConsume(models.MockState{
					Name:             fmt.Sprintf("m-race-%d", id),
					Kind:             models.HTTP,
					ReqBodyNoise:     map[string][]string{"body.region": {}},
					AutoLearnedNoise: "body.region",
				}, 0, true)
			case 3:
				_ = mm.IsLearnWindowDirty()
				_ = mm.IsKnownBackgroundShape(k1)
				_ = mm.GetConsumedMocks()
			case 4:
				if id%20 == 4 {
					mm.CloseActiveTestWindow()
					mm.SetFilteredMocksWithWindow([]*models.Mock{
						newTestHTTPMock("own-1", "GET", "/v1/users/1/profile", models.LifetimePerTest),
					}, now.Add(-5*time.Second), now)
				}
			}
		}(i)
	}
	wg.Wait()
	close(p.errChannel)
	<-doneDrain
}
