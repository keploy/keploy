package http

import (
	"context"
	fmt "fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func spillTestHTTPMock(m *models.Mock) {
	fullResp := m.Spec.HTTPResp
	m.Spec.HTTPResp = nil
	m.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
		cp := *fullResp
		if fullResp.Header != nil {
			cp.Header = make(map[string]string, len(fullResp.Header))
			for k, v := range fullResp.Header {
				cp.Header[k] = v
			}
		}
		return &cp, nil, nil
	})
}

type spilledDynamicTestStore struct {
	*consumedTestStore
	appClock time.Time
	exact    bool
	testName string
}

func (s *spilledDynamicTestStore) AppClock(time.Time) (time.Time, bool) {
	if s.appClock.IsZero() {
		return time.Time{}, false
	}
	return s.appClock, true
}

func (s *spilledDynamicTestStore) ExactServing() bool { return s.exact }

func (s *spilledDynamicTestStore) StagingEpoch() uint64 { return s.viewGen }

func (s *spilledDynamicTestStore) CurrentTestName() string { return s.testName }

// TestSpilledResponse_SixSites_Unit covers the direct internal sites
// (strict_dynamicval.go:3198, :3840, :3960 and strict_word_order.go:963)
// when mocks hold spilled DiskMocks responses (Spec.HTTPResp == nil,
// HasSpilledResponse() == true).
func TestSpilledResponse_SixSites_Unit(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("z", 16<<10)

	// Site 3 (strict_dynamicval.go:3198 + :3254): Lookalike recovery on a
	// consumed spilled GET recording whose date moved with the clock must
	// hydrate the spilled response and echo the live date.
	t.Run("site3_lookalike_recovery_spilled_hydrated_with_echo", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		recDay := "2026-12-25"
		liveDay := "2026-12-26"
		recBody := fmt.Sprintf(`{"day":"%s","pad":"%s"}`, recDay, pad)

		mConsumed := &models.Mock{
			Version: models.GetVersion(),
			Name:    "day-spilled-rec",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/reports?day=" + recDay,
					Header:     map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       recBody,
				},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
				IsFiltered:      true,
			},
		}
		spillTestHTTPMock(mConsumed)
		if !mConsumed.HasSpilledResponse() || mConsumed.Spec.HTTPResp != nil {
			t.Fatal("expected spilled mock")
		}

		// A second unserved mock at the wrong clock date so strictDynamicValMatch
		// enters the lookalike recovery path over consumed mocks.
		mWrongDay := &models.Mock{
			Version: models.GetVersion(),
			Name:    "day-wrong-rec",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/reports?day=2026-11-01",
					Header:     map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"day":"2026-11-01"}`,
				},
				ReqTimestampMock: t0.Add(time.Second),
				ResTimestampMock: t0.Add(time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
				IsFiltered:      true,
			},
		}

		db := &spilledDynamicTestStore{
			consumedTestStore: newConsumedTestStore(false),
			appClock:          liveNow,
			exact:             true,
			testName:          "test-1",
		}
		db.consumed = []*models.Mock{mConsumed}
		db.allMocks = []*models.Mock{mConsumed, mWrongDay}

		if st := servedInReplayFor(db); st != nil {
			st.recordServedByLookalikeWithDateSig(mConsumed.Name, "")
		}

		u, _ := url.Parse("http://api.local/reports?day=" + liveDay)
		in := &req{
			method: nethttp.MethodGet,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}},
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		own := func(*models.Mock) bool { return true }
		got, _, _, err := h.strictDynamicValServe(ctx, in, liveDestination(ctx, in), []*models.Mock{mWrongDay}, own, db, n, true, nil, nil)
		if err != nil {
			t.Fatalf("strictDynamicValMatch err: %v", err)
		}
		if got == nil || got.Spec.HTTPResp == nil {
			t.Fatalf("site 3 (strict_dynamicval.go:3198): expected hydrated recovered mock, got %v", got)
		}
		if got.Spec.HTTPResp.Body != recBody {
			t.Fatalf("site 3: expected hydrated full body (len=%d), got len=%d", len(recBody), len(got.Spec.HTTPResp.Body))
		}
		// Original consumed mock must stay spilled (copy hydrated, not in-place).
		if mConsumed.Spec.HTTPResp != nil || !mConsumed.HasSpilledResponse() {
			t.Fatal("site 3: consumed spilled mock was mutated in place")
		}
	})

	// Site 2 (strict.go:995): When fits contains only a non-owned/other-login
	// recording and the open test has already consumed an exact spilled
	// recording for the live caller, strictServeFitsMode must see the consumed
	// spilled mock via hasHTTPResponseOrSpilled and refuse to steal fits[0].
	t.Run("site2_strict_serve_fits_consumed_spilled_blocks_steal", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mOwnSpilled := &models.Mock{
			Version: models.GetVersion(),
			Name:    "own-spilled-get",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/users/me",
					Header:     map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"user":"own","pad":"` + pad + `"}`,
				},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
				IsFiltered:      true,
			},
		}
		spillTestHTTPMock(mOwnSpilled)

		mStartupOther := &models.Mock{
			Version: models.GetVersion(),
			Name:    "startup-other-get",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/users/me",
					Header:     map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"user":"startup"}`,
				},
				ReqTimestampMock: t0.Add(-5 * time.Second),
				ResTimestampMock: t0.Add(-5*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimeSession,
				LifetimeDerived: true,
			},
		}

		db := &spilledDynamicTestStore{
			consumedTestStore: newConsumedTestStore(false),
			appClock:          liveNow,
			exact:             true,
			testName:          "test-1",
		}
		db.consumed = []*models.Mock{mOwnSpilled}
		db.allMocks = []*models.Mock{mOwnSpilled, mStartupOther}

		u, _ := url.Parse("http://api.local/users/me")
		in := &req{
			method: nethttp.MethodGet,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}},
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		own := func(m *models.Mock) bool { return m != nil && m.Name == mOwnSpilled.Name }
		served, _, _, err := h.strictServeFitsMode(ctx, in, liveDestination(ctx, in), []*models.Mock{mStartupOther}, own, db, n, true, false)
		if err != nil {
			t.Fatalf("strictServeFitsMode err: %v", err)
		}
		if served != nil {
			t.Fatalf("site 2 (strict.go:995): consumed spilled own mock must stop stealing non-owned startup mock, got %s", served.Name)
		}
	})

	// Sites 4 & 5 (strict_dynamicval.go:3840 + :3960): Direct unit verification
	// of strictDynamicRepeatRead hydrating a spilled answered mock before
	// applyDynamicEchoes so the live UUID is echoed in the returned body.
	t.Run("site4_and_5_strictDynamicRepeatRead_spilled_echo", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		recUUID := "11111111-1111-4111-8111-111111111111"
		liveUUID := "44444444-4444-4444-8444-444444444444"
		recBody := fmt.Sprintf(`{"reqId":"%s","pad":"%s"}`, recUUID, pad)

		mAns := &models.Mock{
			Version: models.GetVersion(),
			Name:    "dyn-repeat-spilled",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/items?reqId=" + recUUID,
					Header:     map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       recBody,
				},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
				IsFiltered:      true,
			},
		}
		spillTestHTTPMock(mAns)

		db := &spilledDynamicTestStore{
			consumedTestStore: newConsumedTestStore(false),
			appClock:          liveNow,
			exact:             true,
			testName:          "test-1",
		}
		db.consumed = []*models.Mock{mAns}
		db.allMocks = []*models.Mock{mAns}

		u, _ := url.Parse("http://api.local/items?reqId=" + liveUUID)
		in := &req{
			method: nethttp.MethodGet,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}},
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		got := h.strictDynamicRepeatRead(ctx, in, db, n)
		if got == nil || got.Spec.HTTPResp == nil {
			t.Fatalf("sites 4/5 (strict_dynamicval.go:3840,3960): expected hydrated repeat mock, got %v", got)
		}
		if !strings.Contains(got.Spec.HTTPResp.Body, liveUUID) {
			t.Fatalf("site 5 (strict_dynamicval.go:3960): live UUID %s not echoed into hydrated body (hasRecUUID=%v)", liveUUID, strings.Contains(got.Spec.HTTPResp.Body, recUUID))
		}
		if mAns.Spec.HTTPResp != nil || !mAns.HasSpilledResponse() {
			t.Fatal("sites 4/5: consumed spilled mock was mutated in place")
		}
	})

	// Site 6 (strict_word_order.go:963): tryReclaimWordStolenMock must accept
	// a spilled word-stolen own recording, hydrate its response on a copy, and
	// return the full HTTPResp.
	t.Run("site6_word_reclaim_spilled_hydrated", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		reqBody := `{"action":"create","note":"invoice alpha beta"}`
		respBody := `{"reclaimed":"ok","pad":"` + pad + `"}`

		mStolen := &models.Mock{
			Version: models.GetVersion(),
			Name:    "word-stolen-spilled",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodPost),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.local/notes",
					Header: map[string]string{
						"Host":         "api.local",
						"Content-Type": "application/json",
					},
					Body: reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
				IsFiltered:      true,
			},
		}
		spillTestHTTPMock(mStolen)

		db := &spilledDynamicTestStore{
			consumedTestStore: newConsumedTestStore(false),
			appClock:          liveNow,
			exact:             true,
			testName:          "test-1",
		}
		st := servedInReplayFor(db)
		if st == nil {
			t.Fatal("servedInReplayFor returned nil")
		}
		u, _ := url.Parse("http://api.local/notes")
		otherIn := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{
				"Host":         {"api.local"},
				"Content-Type": {"application/json"},
			},
			body: []byte(`{"action":"create","note":"invoice gamma delta"}`),
		}
		st.recordWordClaim(ctx, db, otherIn, mStolen)

		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{
				"Host":         {"api.local"},
				"Content-Type": {"application/json"},
			},
			body: []byte(reqBody),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		own := func(*models.Mock) bool { return true }
		got := h.strictReclaimWordStolenMock(ctx, in, liveDestination(ctx, in), own, db, n)
		if got == nil || got.Spec.HTTPResp == nil || got.Spec.HTTPResp.Body != respBody {
			t.Fatalf("site 6 (strict_word_order.go:963): expected hydrated reclaimed mock with full body, got %v", got)
		}
		if mStolen.Spec.HTTPResp != nil || !mStolen.HasSpilledResponse() {
			t.Fatal("site 6: spilled mock was mutated in place")
		}
	})
}
