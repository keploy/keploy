package http

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

type trailVarDb struct {
	*varDb
	trails map[string]learn.Trail
}

func (d *trailVarDb) TrailOf(mock string) learn.Trail {
	return d.trails[mock]
}

// TestHTTPTrailingReplayEndedScope verifies that an HTTP trailing mock placed
// in worker: resolves non-run variables from the trailed test's ended scope
// (EndedOf / LookupOf) in the gap after the test ended and in later test
// windows, while failing closed against cross-test leaks, missing trails,
// wrong values, and cross-scope binds.
func TestHTTPTrailingReplayEndedScope(t *testing.T) {
	const (
		testA    = "test-create-a"
		testB    = "test-other-b"
		senderA  = "mock-sender-a"
		senderB  = "mock-sender-b"
		trailM   = "mock-trail-s3"
		recCID   = "550e8400-e29b-41d4-a716-446655440000"
		liveCID  = "9f8886db-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
		otherRec = "11111111-2222-3333-4444-555555555555"
		otherLiv = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		wrongLiv = "deadbeef-dead-beef-dead-beefdeadbeef"
		host     = "storage.example.test:9000"
	)

	makeTrailMock := func(name, usePlace string, withAnswer bool) *models.Mock {
		v := models.MockVariable{
			Recorded: recCID,
			Use:      []string{usePlace},
		}
		respBody := `{"prefix":"org.example/checkpoints/` + recCID + `/","count":0}`
		if withAnswer {
			v.Answer = []string{"body.prefix|urltoken.3"}
		}
		m := reusable(at(varMock(name, "GET",
			"http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+recCID+"/",
			"", 200, respBody,
			models.MockVariables{"cid_var": v},
		), 10))
		m.Spec.HTTPReq.Header["Host"] = host
		return m
	}

	callURL := func(cid string) *req {
		return liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+cid+"/", "")
	}

	bindOne := func(mock, rec, live string) variables.Binding {
		return variables.Binding{Name: "cid_var", Value: live, Recorded: rec, Mock: mock, Place: "body.id"}
	}

	t.Run("serves trailing HTTP mock in gap, later test window, and own window with urltoken and answer rendering", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			usePlace    string
			runningTest string // "" means gap between tests
			runningBind []variables.Binding
			inOwnWindow bool
		}{
			{
				name:        "gap after trailed test ended (urltoken)",
				usePlace:    "url.query.prefix|urltoken.3",
				runningTest: "",
			},
			{
				name:        "later test window with conflicting same-name variable (urltoken)",
				usePlace:    "url.query.prefix|urltoken.3",
				runningTest: testB,
				runningBind: []variables.Binding{bindOne(senderB, otherRec, otherLiv)},
			},
			{
				name:        "later test window with no bindings (urltoken)",
				usePlace:    "url.query.prefix|urltoken.3",
				runningTest: testB,
			},
			{
				name:        "trailed test own window",
				usePlace:    "url.query.prefix|urltoken.3",
				runningTest: testA,
				inOwnWindow: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := &varDb{}
				db.table.KeepEnded()
				db.table.KeepRun()
				if tc.inOwnWindow {
					db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
					if _, _, _, ok := db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderA, recCID, liveCID)}); !ok {
						t.Fatal("failed to bind in testA")
					}
				} else {
					db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
					if _, _, _, ok := db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderA, recCID, liveCID)}); !ok {
						t.Fatal("failed to bind in testA")
					}
					if tc.runningTest == "" {
						// Gap: end testA by starting an unnamed scope (between tests).
						db.table.Start(nil)
					} else {
						db.table.StartOpeningTest(tc.runningTest, func() {}, nil, nil, nil)
						if len(tc.runningBind) > 0 {
							if _, _, _, ok := db.table.BindAll(db.table.Gen(), tc.runningBind); !ok {
								t.Fatal("failed to bind in running test")
							}
						}
					}
				}
				m := makeTrailMock(trailM, tc.usePlace, true)
				db.session = []*models.Mock{m}
				store := &trailVarDb{
					varDb:  db,
					trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
				}
				h := &HTTP{Logger: zap.NewNop()}
				scope := readVarScope(store)
				vs, err := h.variableStage(context.Background(), callURL(liveCID), store, scope, []*models.Mock{m}, nil, nil, nil, true)
				if err != nil {
					t.Fatalf("variableStage error: %v", err)
				}
				if vs.served == nil || vs.served.Name != trailM {
					t.Fatalf("served = %v (diag=%+v); want %s", vs.served, vs.diag, trailM)
				}
				if !strings.Contains(vs.served.Spec.HTTPResp.Body, liveCID) {
					t.Fatalf("rendered response body = %q; want %s substituted from %s's ended scope", vs.served.Spec.HTTPResp.Body, liveCID, testA)
				}
			})
		}
	})

	t.Run("fails closed on missing trailed test, wrong value, cross-test leak, unlisted sender, cross-scope bind, and non-trailing worker", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			trail       learn.Trail
			seedTestA   bool
			seedABinds  []variables.Binding
			runningBind []variables.Binding
			runningNote string
			live        string
			bindOnTrail bool
			wantSubstr  string
		}{
			{
				name:        "trailed test never ran; running test U bound same name and value (must not leak U into T)",
				trail:       learn.Trail{Test: testA, Mocks: []string{senderA}},
				seedTestA:   false,
				runningBind: []variables.Binding{bindOne(senderB, recCID, liveCID)},
				live:        liveCID,
				wantSubstr:  testA,
			},
			{
				name:        "trailed test never ran and running test U noted variable unbound (must not leak U's note)",
				trail:       learn.Trail{Test: testA, Mocks: []string{senderA}},
				seedTestA:   false,
				runningNote: "testB client request bound nothing",
				live:        liveCID,
				wantSubstr:  testA,
			},
			{
				name:       "wrong live value differs from trailed test's bound value",
				trail:      learn.Trail{Test: testA, Mocks: []string{senderA}},
				seedTestA:  true,
				seedABinds: []variables.Binding{bindOne(senderA, recCID, liveCID)},
				live:       wrongLiv,
				wantSubstr: "cid_var",
			},
			{
				name:       "trailed test bound variable at a mock not in trail.Mocks",
				trail:      learn.Trail{Test: testA, Mocks: []string{"mock-other"}},
				seedTestA:  true,
				seedABinds: []variables.Binding{bindOne(senderA, recCID, liveCID)},
				live:       liveCID,
				wantSubstr: testA,
			},
			{
				name:       "trailed test bound variable with another recorded value",
				trail:      learn.Trail{Test: testA, Mocks: []string{senderA}},
				seedTestA:  true,
				seedABinds: []variables.Binding{bindOne(senderA, otherRec, liveCID)},
				live:       liveCID,
				wantSubstr: "another value",
			},
			{
				name:        "trailing mock tries to bind non-run variable in later test's scope",
				trail:       learn.Trail{Test: testA, Mocks: []string{senderA}},
				seedTestA:   true,
				seedABinds:  nil,
				live:        liveCID,
				bindOnTrail: true,
				wantSubstr:  "another test's scope",
			},
			{
				name:       "non-trailing worker HTTP mock never consults EndedOf",
				trail:      learn.Trail{},
				seedTestA:  true,
				seedABinds: []variables.Binding{bindOne(senderA, recCID, liveCID)},
				live:       liveCID,
				wantSubstr: "before the call that binds it",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := &varDb{}
				db.table.KeepEnded()
				db.table.KeepRun()
				if tc.seedTestA {
					db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
					if len(tc.seedABinds) > 0 {
						if _, _, _, ok := db.table.BindAll(db.table.Gen(), tc.seedABinds); !ok {
							t.Fatal("failed to bind in testA")
						}
					}
				}
				db.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
				if len(tc.runningBind) > 0 {
					if _, _, _, ok := db.table.BindAll(db.table.Gen(), tc.runningBind); !ok {
						t.Fatal("failed to bind in testB")
					}
				}
				if tc.runningNote != "" {
					db.table.Note("cid_var", tc.runningNote)
				}
				m := makeTrailMock(trailM, "url.query.prefix|urltoken.3", false)
				if tc.bindOnTrail {
					m.Spec.Variables["cid_var"] = models.MockVariable{Recorded: recCID, Bind: "url.query.prefix|urltoken.3"}
				}
				db.session = []*models.Mock{m}
				store := &trailVarDb{
					varDb:  db,
					trails: map[string]learn.Trail{trailM: tc.trail},
				}
				h := &HTTP{Logger: zap.NewNop()}
				scope := readVarScope(store)
				vs, err := h.variableStage(context.Background(), callURL(tc.live), store, scope, []*models.Mock{m}, nil, nil, nil, true)
				if err != nil {
					t.Fatalf("variableStage error: %v", err)
				}
				if vs.served != nil {
					t.Fatalf("FALSE PASS: served %s", vs.served.Name)
				}
				if vs.diag == nil || vs.diag.variable == nil {
					t.Fatalf("expected variable problem diag; got %+v", vs.diag)
				}
				if tc.wantSubstr != "" && !strings.Contains(vs.diag.variable.why, tc.wantSubstr) {
					t.Errorf("problem why = %q; want substring %q", vs.diag.variable.why, tc.wantSubstr)
				}
				if tc.runningNote != "" && strings.Contains(vs.diag.variable.why, tc.runningNote) {
					t.Errorf("FALSE LEAK: problem why %q leaked running test's note %q", vs.diag.variable.why, tc.runningNote)
				}
				if tc.bindOnTrail {
					if _, leaked := db.table.Lookup("cid_var"); leaked {
						t.Fatal("FALSE LEAK: cross-scope bind polluted testB's table")
					}
				}
			})
		}
	})

	t.Run("selects matching trail among multiple trailing worker mocks on same endpoint", func(t *testing.T) {
		db := &varDb{}
		db.table.KeepEnded()
		db.table.KeepRun()
		db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		_, _, _, _ = db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderA, recCID, liveCID)})
		db.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
		_, _, _, _ = db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderB, otherRec, otherLiv)})
		db.table.Start(nil)

		m1 := makeTrailMock("mock-trail-1", "url.query.prefix|urltoken.3", false)
		m2 := reusable(at(varMock("mock-trail-2", "GET",
			"http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+otherRec+"/",
			"", 200, `{"ok":true}`,
			models.MockVariables{"cid_var": {Recorded: otherRec, Use: []string{"url.query.prefix|urltoken.3"}}},
		), 11))
		m2.Spec.HTTPReq.Header["Host"] = host
		db.session = []*models.Mock{m1, m2}
		store := &trailVarDb{
			varDb: db,
			trails: map[string]learn.Trail{
				"mock-trail-1": {Test: testA, Mocks: []string{senderA}},
				"mock-trail-2": {Test: testB, Mocks: []string{senderB}},
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		scope := readVarScope(store)
		vs, err := h.variableStage(context.Background(), callURL(otherLiv), store, scope, []*models.Mock{m1, m2}, nil, nil, nil, true)
		if err != nil {
			t.Fatalf("variableStage error: %v", err)
		}
		if vs.served == nil || vs.served.Name != "mock-trail-2" {
			t.Fatalf("served = %v (diag=%+v); want mock-trail-2", vs.served, vs.diag)
		}
	})

	t.Run("resolves run-scoped variables from table directly in later test window", func(t *testing.T) {
		db := &varDb{}
		db.table.KeepEnded()
		db.table.KeepRun()
		// Bind run:cid_var in an earlier test (not testA / not in tr.Mocks) so
		// only models.RunVariable -> table.Lookup finds it; table.LookupOf(testA, ...)
		// would reject it.
		runName := models.RunVariablePrefix + "cid_var"
		db.table.StartOpeningTest("test-startup-0", func() {}, nil, nil, nil)
		runBind := variables.Binding{Name: runName, Value: liveCID, Recorded: recCID, Mock: "mock-startup-0", Place: "body.id"}
		if _, _, _, ok := db.table.BindAll(db.table.Gen(), []variables.Binding{runBind}); !ok {
			t.Fatal("failed to bind run variable in startup test")
		}
		db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		db.table.StartOpeningTest(testB, func() {}, nil, nil, nil)

		m := reusable(at(varMock(trailM, "GET",
			"http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+recCID+"/",
			"", 200, `{"ok":true}`,
			models.MockVariables{runName: {Recorded: recCID, Use: []string{"url.query.prefix|urltoken.3"}}},
		), 10))
		m.Spec.HTTPReq.Header["Host"] = host
		db.session = []*models.Mock{m}
		store := &trailVarDb{
			varDb:  db,
			trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
		}
		h := &HTTP{Logger: zap.NewNop()}
		vs, err := h.variableStage(context.Background(), callURL(liveCID), store, readVarScope(store), []*models.Mock{m}, nil, nil, nil, true)
		if err != nil || vs.served == nil || vs.served.Name != trailM {
			t.Fatalf("run variable replay served = %v (diag=%+v err=%v); want %s", vs.served, vs.diag, err, trailM)
		}
	})

	t.Run("answeredAsRecorded reads trailed test scope and never leaks running test scope", func(t *testing.T) {
		tokName := models.RunVariablePrefix + "tok"
		makeAnsMock := func() *models.Mock {
			m := reusable(at(varMock(trailM, "GET",
				"http://"+host+"/artifact-bucket/status",
				"", 200, `{"tok":"`+recCID+`"}`,
				models.MockVariables{tokName: {Recorded: recCID, Answer: []string{"body.tok"}}},
			), 10))
			m.Spec.HTTPReq.Header["Host"] = host
			return m
		}
		reqStatus := func() *req { return liveReq("GET", "http://"+host+"/artifact-bucket/status", "") }
		h := &HTTP{Logger: zap.NewNop()}

		// Negative: testA did NOT mark run-tok as-recorded; running testB DID.
		// Trailing mock of testA must fail closed (must not leak testB's asRecorded).
		negDb := &varDb{}
		negDb.table.KeepEnded()
		negDb.table.KeepRun()
		negDb.table.StartOpeningScope(testA, func(uint64) {}, nil, nil, nil, nil)
		negDb.table.StartOpeningScope(testB, func(uint64) {}, nil, nil, nil, []string{tokName})
		mNeg := makeAnsMock()
		negDb.session = []*models.Mock{mNeg}
		negStore := &trailVarDb{varDb: negDb, trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}}}
		vsNeg, err := h.variableStage(context.Background(), reqStatus(), negStore, readVarScope(negStore), []*models.Mock{mNeg}, nil, nil, nil, true)
		if err != nil || vsNeg.served != nil {
			t.Fatalf("FALSE PASS: trailing mock leaked testB's AnsweredAsRecorded: served=%v err=%v", vsNeg.served, err)
		}

		// Positive: testA DID mark run-tok as-recorded; running testB did NOT.
		posDb := &varDb{}
		posDb.table.KeepEnded()
		posDb.table.KeepRun()
		posDb.table.StartOpeningScope(testA, func(uint64) {}, nil, nil, nil, []string{tokName})
		posDb.table.StartOpeningScope(testB, func(uint64) {}, nil, nil, nil, nil)
		mPos := makeAnsMock()
		posDb.session = []*models.Mock{mPos}
		posStore := &trailVarDb{varDb: posDb, trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}}}
		vsPos, err := h.variableStage(context.Background(), reqStatus(), posStore, readVarScope(posStore), []*models.Mock{mPos}, nil, nil, nil, true)
		if err != nil || vsPos.served == nil || vsPos.served.Name != trailM {
			t.Fatalf("positive AnsweredAsRecordedOf served = %v (diag=%+v err=%v); want %s", vsPos.served, vsPos.diag, err, trailM)
		}
	})

	t.Run("variableMember threads trail so out-of-scope recorded mismatch stays a member", func(t *testing.T) {
		db := &varDb{}
		db.table.KeepEnded()
		db.table.KeepRun()
		db.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		_, _, _, _ = db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderA, otherRec, otherLiv)})
		db.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
		_, _, _, _ = db.table.BindAll(db.table.Gen(), []variables.Binding{bindOne(senderB, otherRec, otherLiv)})

		m := makeTrailMock(trailM, "url.query.prefix|urltoken.3", false)
		db.session = []*models.Mock{m}
		store := &trailVarDb{varDb: db, trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}}}
		h := &HTTP{Logger: zap.NewNop()}
		member := h.variableMember(context.Background(), callURL(liveCID), readVarScope(store), nil, nil, nil)
		if !member(m) {
			t.Fatal("variableMember(trailed mock with recorded-value mismatch) = false; want true (problem belongs to trailed scope)")
		}
	})
}

// trailLearnDb simulates a store with worker trailing mocks, S12Background
// rules, and RecordedBeforeReader for Round F learning tests.
type trailLearnDb struct {
	*learnDb
	trails   map[string]learn.Trail
	bgNames  map[string]bool
	allMocks []*models.Mock
	bgRules  bool
	bgCursor integrations.MockCursor
	vars     *variables.Table
}

func (d *trailLearnDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }

func (d *trailLearnDb) Variables() *variables.Table { return d.vars }

func (d *trailLearnDb) BackgroundCursor() (integrations.MockCursor, bool) {
	if !d.bgRules {
		return nil, false
	}
	return d.bgCursor, true
}

func (d *trailLearnDb) InBackground(name string) bool { return d.bgNames[name] }

func (d *trailLearnDb) RangeRecordedBefore(at time.Time, visit func(*models.Mock) bool) error {
	for _, m := range d.allMocks {
		if m != nil && !m.Spec.ReqTimestampMock.After(at) {
			if !visit(m) {
				break
			}
		}
	}
	return nil
}

// blindTrailLearnDb omits RecordedBeforeReader to test fail-closed refusal.
type blindTrailLearnDb struct {
	*learnDb
	trails  map[string]learn.Trail
	bgNames map[string]bool
	bgRules bool
}

func (d *blindTrailLearnDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }
func (d *blindTrailLearnDb) BackgroundCursor() (integrations.MockCursor, bool) {
	return nil, d.bgRules
}
func (d *blindTrailLearnDb) InBackground(name string) bool { return d.bgNames[name] }

func s3LearnMock(name string, offset time.Duration, host, prefix string) *models.Mock {
	rawURL := "http://" + host + "/artifact-bucket/?list-type=2&prefix=" + prefix
	m := reusable(learnRecorded(name, offset, "GET", rawURL, "", map[string]string{"Host": host}, `{"ok":true}`))
	m.Spec.HTTPReq.URLParams = map[string]string{"list-type": "2", "prefix": prefix}
	return m
}

// TestHTTPTrailingLearnEndedScope verifies full-round learning for an HTTP
// trailing mock placed in worker: arriving in the gap after the trailed test
// ended or inside a later test's window (including under background rules),
// plus fail-closed guards against cross-test leaks, unsent trails, blind
// stores, and non-trailing worker mocks.
func TestHTTPTrailingLearnEndedScope(t *testing.T) {
	const (
		testA    = "test-create-a"
		testB    = "test-other-b"
		senderA  = "mock-sender-a"
		senderB  = "mock-sender-b"
		sender0  = "mock-sender-0"
		trailM   = "mock-trail-s3"
		recCID   = "550e8400-e29b-41d4-a716-446655440000"
		liveCID  = "9f8886db-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
		otherLiv = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		host     = "storage.example.test:9000"
	)

	makeSender := func(name string, offset time.Duration, id string) *models.Mock {
		return learnRecorded(name, offset, "POST", "http://api.test/clusters", `{"id":"`+id+`"}`, nil, `{"ok":true}`)
	}

	runRound := func(t *testing.T, inGap bool, runSenderA, runSenderB, runSender0 bool, liveCallID, senderBLive string, trail learn.Trail, blind bool) (*models.Mock, *learnMiss, *learnDb) {
		t.Helper()
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		m0 := makeSender(sender0, 1*time.Second, recCID)
		mA := makeSender(senderA, 3*time.Second, recCID)
		mB := makeSender(senderB, 5*time.Second, recCID)
		mTrail := s3LearnMock(trailM, 8*time.Second, host, "org.example/checkpoints/"+recCID+"/")

		if runSender0 {
			tracker.Begin()
			db0 := &learnDb{perTest: []*models.Mock{m0}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCallID+`"}`), db0, n, opts); err != nil || got == nil {
				t.Fatalf("test-0 sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()
		}
		if runSenderA {
			tracker.Begin()
			dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCID+`"}`), dbA, n, opts); err != nil || got == nil {
				t.Fatalf("test-A sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()
		}
		if !inGap {
			tracker.Begin()
			if runSenderB {
				dbB := &learnDb{perTest: []*models.Mock{mB}, observe: tracker.ServedMock}
				if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+senderBLive+`"}`), dbB, n, opts); err != nil || got == nil {
					t.Fatalf("test-B sender failed: got=%v miss=%+v err=%v", got, miss, err)
				}
			}
		}

		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}},
			observe:   tracker.ServedMock,
		}
		trails := map[string]learn.Trail{}
		if trail.Test != "" {
			trails[trailM] = trail
		}
		var db integrations.MockMemDb
		if blind {
			db = &blindTrailLearnDb{
				learnDb: base,
				trails:  trails,
				bgNames: map[string]bool{trailM: true},
				bgRules: true,
			}
		} else {
			db = &trailLearnDb{
				learnDb:  base,
				trails:   trails,
				bgNames:  map[string]bool{trailM: true},
				allMocks: []*models.Mock{m0, mA, mB, mTrail},
				bgRules:  true,
			}
		}
		call := liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveCallID+"/", "")
		got, miss, err := h.learnMatch(ctx, call, db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch error: %v", err)
		}
		return got, miss, base
	}

	t.Run("learns trailing HTTP mock in gap and in later test window under background rules", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			inGap bool
			runB  bool
		}{
			{"gap after trailed test ended", true, false},
			{"later test window under background rules", false, false},
			{"later test window where running test U also referenced recCID with liveCID", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.runB && !provenswitch.On() {
					// test-B referencing test-A's earlier value requires cross-test
					// run variables, which are only enabled under the proven switch.
					return
				}
				got, miss, base := runRound(t, tc.inGap, true, tc.runB, false, liveCID, liveCID, learn.Trail{Test: testA, Mocks: []string{senderA}}, false)
				if !tc.inGap && !provenswitch.On() {
					// Without the proven switch, cross-test run-scoped variable
					// binds are disabled, so the later-test call must fail closed.
					if got != nil || miss == nil || len(base.pooled) != 0 {
						t.Fatalf("FALSE PASS without proven switch: got=%v miss=%+v pooled=%+v", got, miss, base.pooled)
					}
					return
				}
				if got == nil || got.Name != trailM {
					t.Fatalf("learnMatch = %v (miss=%+v); want %s", got, miss, trailM)
				}
				if len(base.pooled) != 1 {
					t.Fatalf("pooled updates = %d; want 1", len(base.pooled))
				}
				learnedVars := base.pooled[0].Spec.Learned()
				learnedBinds := base.pooled[0].Spec.LearnedBinds()
				var varName string
				for k, v := range learnedVars {
					if v.Recorded == recCID && slices.Equal(v.Use, []string{"url.query.prefix|urltoken.3"}) {
						varName = k
					}
				}
				if varName == "" {
					t.Fatalf("learned vars = %+v; want url.query.prefix|urltoken.3 recorded=%s", learnedVars, recCID)
				}
				if tc.inGap {
					if models.RunVariable(varName) {
						t.Errorf("gap variable %q is unexpectedly a run variable", varName)
					}
				} else if !models.RunVariable(varName) {
					t.Errorf("later-test variable %q is not a run variable; want models.RunVariable", varName)
				}
				bind, ok := learnedBinds[senderA][varName]
				if !ok || bind.Bind != "body.id" {
					t.Fatalf("learned binds = %+v; want %s bound at %s body.id", learnedBinds, varName, senderA)
				}

				// End-to-end replay check: apply learned binds to senderA and learned
				// vars to trailM, run senderA in testA, move to testB, and verify
				// trailM serves testA's fresh live ID and refuses a wrong ID.
				const (
					replayLive  = "12345678-9abc-def0-1234-56789abcdef0"
					replayWrong = "00000000-0000-0000-0000-000000000000"
				)
				rSender := makeSender(senderA, 3*time.Second, recCID)
				rSender.Spec.Variables = learnedBinds[senderA]
				rTrail := s3LearnMock(trailM, 8*time.Second, host, "org.example/checkpoints/"+recCID+"/")
				rTrail.Spec.Variables = learnedVars

				rdb := &varDb{perTest: []*models.Mock{rSender}, session: []*models.Mock{rTrail}}
				rdb.table.KeepEnded()
				rdb.table.KeepRun()
				rdb.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
				rStore := &trailVarDb{
					varDb:  rdb,
					trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
				}
				rh := &HTTP{Logger: zap.NewNop()}
				vsA, err := rh.variableStage(context.Background(), liveReq("POST", "http://api.test/clusters", `{"id":"`+replayLive+`"}`), rStore, readVarScope(rStore), []*models.Mock{rSender}, nil, nil, nil, true)
				if err != nil || vsA.served == nil {
					t.Fatalf("replay senderA failed: served=%v diag=%+v err=%v", vsA.served, vsA.diag, err)
				}
				rdb.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
				vsOK, err := rh.variableStage(context.Background(), liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+replayLive+"/", ""), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
				if err != nil || vsOK.served == nil || vsOK.served.Name != trailM {
					t.Fatalf("replay trailM in testB failed: served=%v diag=%+v err=%v", vsOK.served, vsOK.diag, err)
				}
				vsBad, err := rh.variableStage(context.Background(), liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+replayWrong+"/", ""), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
				if err != nil || vsBad.served != nil {
					t.Fatalf("FALSE PASS: replay trailM accepted wrong ID: served=%v err=%v", vsBad.served, err)
				}
			})
		}
	})

	t.Run("fails closed on cross-test leak from running U or unrelated T0, unsent T, blind store, and non-trailing worker", func(t *testing.T) {
		for _, tc := range []struct {
			label                          string
			inGap, runA, runB, run0, blind bool
			live                           string
			trail                          learn.Trail
		}{
			{label: "running test U sent value that T did not (must not leak U)", inGap: false, runA: false, runB: true, run0: false, live: liveCID, trail: learn.Trail{Test: testA, Mocks: []string{senderA}}},
			{label: "unrelated earlier test T0 sent value that T did not (must not leak T0)", inGap: false, runA: false, runB: false, run0: true, live: liveCID, trail: learn.Trail{Test: testA, Mocks: []string{senderA}}},
			{label: "trailed test A sent liveCID but trailing call carries wrong value", inGap: false, runA: true, runB: false, run0: false, live: otherLiv, trail: learn.Trail{Test: testA, Mocks: []string{senderA}}},
			{label: "trailed test A never ran (unsent sender in RangeRecordedBefore)", inGap: false, runA: false, runB: false, run0: false, live: liveCID, trail: learn.Trail{Test: testA, Mocks: []string{senderA}}},
			{label: "blind store without RecordedBeforeReader refuses trail fail-closed", inGap: true, runA: true, runB: false, run0: false, blind: true, live: liveCID, trail: learn.Trail{Test: testA, Mocks: []string{senderA}}},
			{label: "non-trailing worker mock in later test window under background rules", inGap: false, runA: true, runB: false, run0: false, live: liveCID, trail: learn.Trail{}},
		} {
			t.Run(tc.label, func(t *testing.T) {
				got, miss, base := runRound(t, tc.inGap, tc.runA, tc.runB, tc.run0, tc.live, tc.live, tc.trail, tc.blind)
				if got != nil || miss == nil {
					t.Fatalf("FALSE PASS: got=%v miss=%+v; want refused", got, miss)
				}
				if len(base.pooled) != 0 {
					t.Fatalf("FALSE LEARN: pooled updated %+v; want none", base.pooled)
				}
			})
		}
	})

	t.Run("changedURLToken fails closed when surrounding bytes or multiple tokens differ", func(t *testing.T) {
		if idx, rt, lt, ok := changedURLToken("org.example/checkpoints/"+recCID+"/", "org.example/checkpoints/"+liveCID+"/"); !ok || idx != 3 || rt != recCID || lt != liveCID {
			t.Fatalf("changedURLToken(valid) = (%d, %q, %q, %v)", idx, rt, lt, ok)
		}
		for _, bad := range []struct{ name, rec, live string }{
			{"missing trailing slash", "org.example/checkpoints/" + recCID + "/", "org.example/checkpoints/" + liveCID},
			{"changed separator", "org.example/checkpoints/" + recCID + "/", "org.example/checkpoints." + liveCID + "/"},
			{"two tokens changed", "org.example/checkpoints/" + recCID + "/", "other.example/checkpoints/" + liveCID + "/"},
			{"identical strings", "org.example/checkpoints/" + recCID + "/", "org.example/checkpoints/" + recCID + "/"},
		} {
			if idx, rt, lt, ok := changedURLToken(bad.rec, bad.live); ok {
				t.Errorf("FALSE PASS changedURLToken(%s) = (%d, %q, %q, true); want false", bad.name, idx, rt, lt)
			}
		}
	})

	t.Run("trailEarlier demotes out-of-scope exchanges while keeping them as evidence", func(t *testing.T) {
		eStartup := learn.Earlier{Mock: "mock-startup", StartUp: true, Run: true}
		eTrail := learn.Earlier{Mock: senderA, Run: true}
		eOther := learn.Earlier{Mock: sender0, Run: true}
		eOwnU := learn.Earlier{Mock: senderB, Own: true}
		eGivenU := learn.Earlier{Mock: "test case tc-b", Given: true}
		all := []learn.Earlier{eStartup, eTrail, eOther, eOwnU, eGivenU}
		tr := learn.Trail{Test: testA, Mocks: []string{senderA}}
		got := trailEarlier(all, tr)
		if len(got) != len(all) {
			t.Fatalf("trailEarlier len = %d; want %d (keep all as fail-closed evidence)", len(got), len(all))
		}
		if !got[0].StartUp || !got[1].Run {
			t.Fatalf("trailEarlier modified in-scope entries: %+v", got[:2])
		}
		if got[2].Own || got[2].Run || got[2].StartUp {
			t.Fatalf("trailEarlier did not demote unrelated earlier test T0: %+v", got[2])
		}
		if got[3].Own || got[3].Run || got[3].StartUp {
			t.Fatalf("trailEarlier did not demote running test U exchange: %+v", got[3])
		}
		if !got[4].Given || got[4].Own || got[4].Run {
			t.Fatalf("trailEarlier corrupted Given evidence entry: %+v", got[4])
		}
		gotNone := trailEarlier(all, learn.Trail{})
		if len(gotNone) != len(all) || !gotNone[2].Run || !gotNone[3].Own {
			t.Fatalf("trailEarlier(non-trailing) altered entries: %+v", gotNone)
		}
	})

	t.Run("learns and replays trailed Given variable from EndedOf while failing closed when only running test U gave it", func(t *testing.T) {
		const (
			otherRec    = "11111111-2222-3333-4444-555555555555"
			replayLive  = "12345678-9abc-def0-1234-56789abcdef0"
			replayWrong = "00000000-0000-0000-0000-000000000000"
		)
		// Positive: testA gave cluster_id in its ended scope; testB is running
		// with a conflicting Given. Round F learns cluster_id from EndedOf(testA)
		// and Replay resolves it via trailedLookup (allowing b.Given).
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		var tbl variables.Table
		tbl.KeepEnded()
		tbl.KeepRun()
		tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
		if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: liveCID, Recorded: recCID,
			Mock: "test case " + testA, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind testA Given")
		}
		tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)
		if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: otherLiv, Recorded: otherRec,
			Mock: "test case " + testB, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind testB Given")
		}

		tracker.Begin()
		tracker.End()
		tracker.Begin()

		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"id":"`+recCID+`"}`))
		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{mTrail},
			bgRules:  true,
			vars:     &tbl,
		}
		got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("learnMatch trailed Given = %v (miss=%+v err=%v); want %s", got, miss, err, trailM)
		}
		if !strings.Contains(got.Spec.HTTPResp.Body, liveCID) {
			t.Fatalf("served response = %q; want %s rendered from testA Given", got.Spec.HTTPResp.Body, liveCID)
		}
		if len(base.pooled) != 1 {
			t.Fatalf("pooled updates = %d; want 1", len(base.pooled))
		}
		learnedVars := base.pooled[0].Spec.Learned()
		gv, ok := learnedVars["cluster_id"]
		if !ok || gv.Recorded != recCID || !slices.Equal(gv.Use, []string{"body.id"}) {
			t.Fatalf("learned vars = %+v; want cluster_id use=[body.id] recorded=%s", learnedVars, recCID)
		}
		if len(base.pooled[0].Spec.LearnedBinds()) != 0 {
			t.Fatalf("unexpected learned binds for Given variable: %+v", base.pooled[0].Spec.LearnedBinds())
		}

		// Replay: testA ends with Given cluster_id=replayLive (Mock="test case testA",
		// NOT in tr.Mocks), then testB runs with conflicting Given. Replay must serve
		// replayLive and render it in response, and refuse replayWrong.
		rTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"id":"`+recCID+`"}`))
		rTrail.Spec.Variables = learnedVars
		rdb := &varDb{session: []*models.Mock{rTrail}}
		rdb.table.KeepEnded()
		rdb.table.KeepRun()
		rdb.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		if _, _, _, ok := rdb.table.BindAll(rdb.table.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: replayLive, Recorded: recCID,
			Mock: "test case " + testA, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind replay testA Given")
		}
		rdb.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
		if _, _, _, ok := rdb.table.BindAll(rdb.table.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: otherLiv, Recorded: otherRec,
			Mock: "test case " + testB, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind replay testB Given")
		}
		rStore := &trailVarDb{
			varDb:  rdb,
			trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
		}
		rh := &HTTP{Logger: zap.NewNop()}
		vsOK, err := rh.variableStage(context.Background(), liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+replayLive+`"}`), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
		if err != nil || vsOK.served == nil || vsOK.served.Name != trailM {
			t.Fatalf("replay trailed Given in testB failed: served=%v diag=%+v err=%v", vsOK.served, vsOK.diag, err)
		}
		if !strings.Contains(vsOK.served.Spec.HTTPResp.Body, replayLive) {
			t.Fatalf("replay trailed Given response = %q; want %s", vsOK.served.Spec.HTTPResp.Body, replayLive)
		}
		vsBad, err := rh.variableStage(context.Background(), liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+replayWrong+`"}`), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
		if err != nil || vsBad.served != nil {
			t.Fatalf("FALSE PASS: replay trailed Given accepted wrong value: served=%v err=%v", vsBad.served, err)
		}

		// Negative: only running testB gave cluster_id (testA never gave it).
		// Both Round F learn and Replay must NOT leak testB's Given into testA's trail.
		var leakTbl variables.Table
		leakTbl.KeepEnded()
		leakTbl.KeepRun()
		leakTbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
		leakTbl.StartOpeningTest(testB, func() {}, nil, nil, nil)
		if _, _, _, ok := leakTbl.BindAll(leakTbl.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: liveCID, Recorded: recCID,
			Mock: "test case " + testB, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind leak testB Given")
		}
		negTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"ok":true}`))
		negBase := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{negTrail}},
			observe:   tracker.ServedMock,
		}
		negDb := &trailLearnDb{
			learnDb:  negBase,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{makeSender(senderA, 3*time.Second, recCID), negTrail},
			bgRules:  true,
			vars:     &leakTbl,
		}
		negGot, negMiss, err := h.learnMatch(ctx, liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), negDb, n, opts)
		if err != nil {
			t.Fatalf("neg learnMatch error: %v", err)
		}
		if negGot != nil || negMiss == nil || len(negBase.pooled) != 0 {
			t.Fatalf("FALSE PASS: learnMatch leaked testB Given into testA trail: got=%v miss=%+v pooled=%+v", negGot, negMiss, negBase.pooled)
		}
		negReplayDb := &varDb{session: []*models.Mock{rTrail}}
		negReplayDb.table.KeepEnded()
		negReplayDb.table.KeepRun()
		negReplayDb.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		negReplayDb.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
		if _, _, _, ok := negReplayDb.table.BindAll(negReplayDb.table.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: liveCID, Recorded: recCID,
			Mock: "test case " + testB, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind negReplay testB Given")
		}
		negReplayStore := &trailVarDb{
			varDb:  negReplayDb,
			trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
		}
		vsLeak, err := rh.variableStage(context.Background(), liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), negReplayStore, readVarScope(negReplayStore), []*models.Mock{rTrail}, nil, nil, nil, true)
		if err != nil || vsLeak.served != nil {
			t.Fatalf("FALSE PASS: replay leaked testB Given into testA trail: served=%v err=%v", vsLeak.served, err)
		}
	})

	t.Run("declaredPlan passes trail and EndedOf givens for exact trailing mock with declared noise", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, _, opts := learnAmbient()
		n := h.newLearnNoise(opts, map[string][]string{"id": {}}, nil)

		var tbl variables.Table
		tbl.KeepEnded()
		tbl.KeepRun()
		tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
		if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: liveCID, Recorded: recCID,
			Mock: "test case " + testA, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind testA Given")
		}
		tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)

		mA := makeSender(senderA, 3*time.Second, recCID)
		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCID+`"}`), dbA, h.newLearnNoise(opts, nil, nil), opts); err != nil || got == nil {
			t.Fatalf("testA sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()
		tracker.Begin()

		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"id":"`+recCID+`"}`))
		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{mA, mTrail},
			bgRules:  true,
			vars:     &tbl,
		}
		got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("declaredPlan learnMatch = %v (miss=%+v err=%v); want %s", got, miss, err, trailM)
		}
		if !strings.Contains(got.Spec.HTTPResp.Body, liveCID) {
			t.Fatalf("declaredPlan response = %q; want %s rewritten from trailed scope", got.Spec.HTTPResp.Body, liveCID)
		}
		if len(base.pooled) != 1 {
			t.Fatalf("declaredPlan pooled updates = %d; want 1", len(base.pooled))
		}
		if _, ok := base.pooled[0].Spec.Learned()["cluster_id"]; !ok {
			t.Fatalf("declaredPlan learned vars = %+v; want cluster_id from EndedOf(testA)", base.pooled[0].Spec.Learned())
		}
	})

	t.Run("learns and replays percent-encoded %2F query prefix end-to-end", func(t *testing.T) {
		const (
			replayLive  = "12345678-9abc-def0-1234-56789abcdef0"
			replayWrong = "00000000-0000-0000-0000-000000000000"
		)
		encPrefix := func(id string) string {
			return "org.example%2Fcheckpoints%2F" + id + "%2F"
		}
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		mA := makeSender(senderA, 3*time.Second, recCID)
		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCID+`"}`), dbA, n, opts); err != nil || got == nil {
			t.Fatalf("testA sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		rawRecURL := "http://" + host + "/artifact-bucket/?list-type=2&prefix=" + encPrefix(recCID)
		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "GET", rawRecURL, "", map[string]string{"Host": host}, `{"ok":true}`))
		mTrail.Spec.HTTPReq.URLParams = map[string]string{"list-type": "2", "prefix": "org.example/checkpoints/" + recCID + "/"}
		base := &learnDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}},
			observe:   tracker.ServedMock,
		}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{mA, mTrail},
			bgRules:  true,
		}
		got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix="+encPrefix(liveCID), ""), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("percent-encoded learnMatch = %v (miss=%+v err=%v); want %s", got, miss, err, trailM)
		}
		if len(base.pooled) != 1 {
			t.Fatalf("percent-encoded pooled updates = %d; want 1", len(base.pooled))
		}
		learnedVars := base.pooled[0].Spec.Learned()
		learnedBinds := base.pooled[0].Spec.LearnedBinds()
		var varName string
		for k, v := range learnedVars {
			if v.Recorded == recCID && slices.Equal(v.Use, []string{"url.query.prefix|urltoken.3"}) {
				varName = k
			}
		}
		if varName == "" {
			t.Fatalf("percent-encoded learned vars = %+v; want url.query.prefix|urltoken.3 recorded=%s", learnedVars, recCID)
		}

		// Replay with percent-encoded %2F live URL in testB window.
		rSender := makeSender(senderA, 3*time.Second, recCID)
		rSender.Spec.Variables = learnedBinds[senderA]
		rTrail := reusable(learnRecorded(trailM, 8*time.Second, "GET", rawRecURL, "", map[string]string{"Host": host}, `{"ok":true}`))
		rTrail.Spec.HTTPReq.URLParams = map[string]string{"list-type": "2", "prefix": "org.example/checkpoints/" + recCID + "/"}
		rTrail.Spec.Variables = learnedVars
		rdb := &varDb{perTest: []*models.Mock{rSender}, session: []*models.Mock{rTrail}}
		rdb.table.KeepEnded()
		rdb.table.KeepRun()
		rdb.table.StartOpeningTest(testA, func() {}, nil, nil, nil)
		rStore := &trailVarDb{
			varDb:  rdb,
			trails: map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
		}
		rh := &HTTP{Logger: zap.NewNop()}
		vsA, err := rh.variableStage(context.Background(), liveReq("POST", "http://api.test/clusters", `{"id":"`+replayLive+`"}`), rStore, readVarScope(rStore), []*models.Mock{rSender}, nil, nil, nil, true)
		if err != nil || vsA.served == nil {
			t.Fatalf("replay senderA failed: served=%v diag=%+v err=%v", vsA.served, vsA.diag, err)
		}
		rdb.table.StartOpeningTest(testB, func() {}, nil, nil, nil)
		vsOK, err := rh.variableStage(context.Background(), liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix="+encPrefix(replayLive), ""), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
		if err != nil || vsOK.served == nil || vsOK.served.Name != trailM {
			t.Fatalf("percent-encoded replay failed: served=%v diag=%+v err=%v", vsOK.served, vsOK.diag, err)
		}
		vsBad, err := rh.variableStage(context.Background(), liveReq("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix="+encPrefix(replayWrong), ""), rStore, readVarScope(rStore), []*models.Mock{rTrail}, nil, nil, nil, true)
		if err != nil || vsBad.served != nil {
			t.Fatalf("FALSE PASS: percent-encoded replay accepted wrong ID: served=%v err=%v", vsBad.served, err)
		}
	})

	t.Run("learnPlanWithTrail allows own-window Client+Given and passes token leaf to AnsweredWhole", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		tracker.Begin()
		test := tracker.Epoch()
		tr := learn.Trail{Test: testA, Mocks: []string{senderA}}
		m := &models.Mock{Name: trailM}
		jsonReq := learn.Shape{Fixed: map[string]string{"body": "json"}}

		// from.Client && from.Given allowed only when inOwnTrail == true.
		clientLearned := []learn.Learned{{
			Kind:     learn.KindVariable,
			Recorded: learn.Leaf{Path: "body.id", Value: recCID, Type: learn.String},
			Live:     learn.Leaf{Path: "body.id", Value: liveCID, Type: learn.String},
			From: learn.Place{
				Mock:   "test case " + testA,
				Path:   "body.id",
				Var:    "body.id",
				Side:   learn.Request,
				Whole:  true,
				Client: true,
				Given:  true,
				Live:   liveCID,
			},
		}}
		if p, why := learnPlanWithTrail(tracker, test, m, jsonReq, false, tr, true, clientLearned, nil, nil); why != "" || len(p.vars) != 1 {
			t.Fatalf("learnPlanWithTrail(inOwnTrail=true, Client+Given) = (%+v, %q); want 1 var, no error", p.vars, why)
		}
		if p, why := learnPlanWithTrail(tracker, test, m, jsonReq, false, tr, false, clientLearned, nil, nil); why == "" || len(p.vars) != 0 {
			t.Fatalf("FALSE PASS: learnPlanWithTrail(inOwnTrail=false, Client+Given) = (%+v, %q); want refused", p.vars, why)
		}

		// When trailTokenIdx >= 0 and from.Mock answered the token whole,
		// AnsweredWhole checks token leaf u (not whole leaf r), suppressing ByForm.
		const (
			recTS  = "1767323045"
			liveTS = "1780819750"
		)
		earlier := []learn.Earlier{{
			Mock: senderA,
			Seen: []learn.Seen{
				{Side: learn.Request, Leaf: learn.Leaf{Path: "body.ts", Value: recTS, Type: learn.String}},
				{Side: learn.Response, Leaf: learn.Leaf{Path: "body.ts", Value: recTS, Type: learn.String}},
			},
		}}
		byForm := models.ClockOffset{Form: "unix"}
		tokLearned := []learn.Learned{{
			Kind:     learn.KindVariable,
			Recorded: learn.Leaf{Path: "url.query.prefix", Value: "org.example/checkpoints/" + recTS + "/", Type: learn.String},
			Live:     learn.Leaf{Path: "url.query.prefix", Value: "org.example/checkpoints/" + liveTS + "/", Type: learn.String},
			From: learn.Place{
				Mock:  senderA,
				Path:  "body.ts",
				Var:   "body.ts",
				Side:  learn.Request,
				Whole: false,
				Own:   true,
				Live:  liveTS,
			},
			ByForm: &byForm,
		}}
		p, why := learnPlanWithTrail(tracker, test, m, learn.Shape{}, false, tr, false, tokLearned, earlier, nil)
		if why != "" || len(p.vars) != 1 {
			t.Fatalf("learnPlanWithTrail(trailToken + AnsweredWhole) = (%+v, %q); want 1 var, no error", p.vars, why)
		}
		for name, v := range p.vars {
			if len(v.ByForm) != 0 {
				t.Fatalf("var %s unexpectedly set ByForm=%+v despite senderA answering token whole", name, v.ByForm)
			}
		}
	})
}

func learnAmbient() (*HTTP, learnNoise, models.OutgoingOptions) {
	h := newHTTP()
	opts := models.OutgoingOptions{Learn: true}
	return h, h.newLearnNoise(opts, nil, nil), opts
}

type trailBgLearnDb struct {
	*bgLearnDb
	trails map[string]learn.Trail
}

func (d *trailBgLearnDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }

// TestHTTPTrailingBackgroundNeverAnswersOneCallMoreThanTheTestRecorded verifies
// that marking a background copy as trailing an earlier test never drops the
// open test's one-call-more-than-recorded guard.
func TestHTTPTrailingBackgroundNeverAnswersOneCallMoreThanTheTestRecorded(t *testing.T) {
	for _, marked := range []bool{false, true} {
		name := "unmarked"
		if marked {
			name = "trails_earlier_test"
		}
		t.Run(name, func(t *testing.T) {
			h, n, opts := learnAmbient()
			tr := learn.NewTracker()
			tr.Begin()
			ctx := learn.WithTracker(context.Background(), tr)
			own := learnRecorded("mock-0", 0, "POST", "/a", `{"id":"x"}`, nil, `{"from":"own"}`)
			bg := learnRecorded("bg-0", 5*time.Second, "POST", "/a", `{"id":"x"}`, nil, `{"from":"bg"}`)
			trails := map[string]learn.Trail{}
			if marked {
				trails[bg.Name] = learn.Trail{Test: "test-earlier", Mocks: []string{"mock-earlier-sender"}}
			}
			db := &trailBgLearnDb{
				bgLearnDb: &bgLearnDb{
					learnDb: &learnDb{
						mockMemDb: mockMemDb{mocks: []*models.Mock{bg}},
						perTest:   []*models.Mock{own},
						pool:      map[time.Time]bool{bg.Spec.ReqTimestampMock: true},
						observe:   tr.ServedMock,
					},
					bg: map[string]bool{bg.Name: true},
				},
				trails: trails,
			}
			call := func() string {
				served, _, err := h.learnMatch(ctx, live("POST", "/a", `{"id":"x"}`, nil), db, n, opts)
				if err != nil {
					t.Fatal(err)
				}
				if served == nil {
					return ""
				}
				return served.Name
			}
			if got := call(); got != own.Name {
				t.Fatalf("first POST /a answered by %q; want own %s", got, own.Name)
			}
			if got := call(); got != "" {
				t.Fatalf("FALSE PASS: the open test's extra POST /a was answered by %q", got)
			}
		})
	}
}

// TestHTTPTrailingSecondValueFromAnotherTestIsNotNoise verifies that a trailing
// call carrying a second value whose only earlier source belongs to another
// test (whether that earlier test ran in this round, was skipped in a partial
// run, or came from the running test case's own request) is never learned as
// noise.
func TestHTTPTrailingSecondValueFromAnotherTestIsNotNoise(t *testing.T) {
	const (
		testA   = "test-create-a"
		senderA = "mock-sender-a"
		sender0 = "mock-sender-0"
		trailM  = "mock-trail-s3"
		recCID  = "550e8400-e29b-41d4-a716-446655440000"
		liveCID = "9f8886db-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
		recOWN  = "own-7c1e2a9b4d"
		liveOWN = "own-5f0d3e8a21"
		host    = "storage.example.test:9000"
	)
	buildURL := func(cid, owner string) string {
		return "http://" + host + "/artifact-bucket/?list-type=2&owner=" + owner + "&prefix=org.example/checkpoints/" + cid + "/"
	}
	for _, tc := range []struct {
		name     string
		run0     bool
		withUReq bool
	}{
		{"earlier_test_ran_in_round", true, false},
		{"earlier_test_skipped_in_partial_run", false, false},
		{"running_test_case_request_held_value", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := learn.NewTracker()
			tracker.NewSet()
			ctx := learn.WithTracker(context.Background(), tracker)
			h, n, opts := learnAmbient()
			m0 := learnRecorded(sender0, 1*time.Second, "POST", "http://api.test/owners", `{"owner":"`+recOWN+`"}`, nil, `{"ok":true}`)
			mA := learnRecorded(senderA, 3*time.Second, "POST", "http://api.test/clusters", `{"id":"`+recCID+`"}`, nil, `{"ok":true}`)
			mTrail := reusable(learnRecorded(trailM, 8*time.Second, "GET", buildURL(recCID, recOWN), "", map[string]string{"Host": host}, `{"ok":true}`))
			mTrail.Spec.HTTPReq.URLParams = map[string]string{"list-type": "2", "owner": recOWN, "prefix": "org.example/checkpoints/" + recCID + "/"}
			if tc.run0 {
				tracker.Begin()
				db0 := &learnDb{perTest: []*models.Mock{m0}, observe: tracker.ServedMock}
				if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/owners", `{"owner":"`+liveOWN+`"}`), db0, n, opts); err != nil || got == nil {
					t.Fatalf("earlier test sender: got=%v miss=%+v err=%v", got, miss, err)
				}
				tracker.End()
			}
			tracker.Begin()
			dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCID+`"}`), dbA, n, opts); err != nil || got == nil {
				t.Fatalf("trailed test sender: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()
			allMocks := []*models.Mock{m0, mA, mTrail}
			callCID := liveCID
			call := liveReq("GET", buildURL(callCID, liveOWN), "")
			if tc.withUReq {
				// Running test U's own client request carries recOWN -> liveOWN;
				// keep prefix unchanged so only url.query.owner drifts and no
				// earlier mock holds recOWN (only U's test case is its source).
				allMocks = []*models.Mock{mA, mTrail}
				callCID = recCID
				tracker.Begin()
				sent := time.Now()
				recReq := &models.HTTPReq{
					Method:    models.Method("POST"),
					URL:       "http://app.test/owners",
					Timestamp: mTrail.Spec.ReqTimestampMock.Add(-time.Second),
					Header:    map[string]string{"Content-Type": "application/json"},
					Body:      `{"owner":"` + recOWN + `"}`,
				}
				liveCase := *recReq
				liveCase.Body = `{"owner":"` + liveOWN + `"}`
				liveCase.Timestamp = sent
				tracker.SetCases([]learn.ClientCase{{Name: "post-owners-u", Req: recReq}})
				if !tracker.Incoming(&liveCase, "", sent) {
					t.Fatal("incoming client test request did not pair")
				}
				call = liveReq("GET", buildURL(callCID, liveOWN), "")
				call.arrived = sent.Add(2 * time.Millisecond)
			}
			base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}}, observe: tracker.ServedMock}
			db := &trailLearnDb{
				learnDb:  base,
				trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
				bgNames:  map[string]bool{trailM: true},
				allMocks: allMocks,
				bgRules:  true,
			}
			got, miss, err := h.learnMatch(ctx, call, db, n, opts)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Logf("refused (fail closed): %+v", miss)
				return
			}
			var noise map[string][]string
			if len(base.pooled) > 0 {
				noise = base.pooled[0].Spec.ReqBodyNoise
			}
			for k := range noise {
				if k == "url.query.owner" || k == "url.query" {
					t.Fatalf("FALSE PASS: %s, a value held only by another test, was learned as noise on a trailing recording (%v)", k, noise)
				}
			}
			t.Fatalf("FALSE PASS: served %s despite out-of-scope value (noise=%v)", got.Name, noise)
		})
	}
}

type trailRoundDb struct {
	*fullRoundTestDb
	trails   map[string]learn.Trail
	allMocks []*models.Mock
	vars     *variables.Table
	pooled   []*models.Mock
}

type trailRoundScope struct {
	integrations.RoundScope
	parent *trailRoundDb
}

func (s *trailRoundScope) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	ok := s.RoundScope.UpdateUnFilteredMock(oldMock, newMock)
	if ok && newMock != nil {
		s.parent.pooled = append(s.parent.pooled, newMock)
	}
	return ok
}

func (d *trailRoundDb) TrailOf(mock string) learn.Trail { return d.trails[mock] }
func (d *trailRoundDb) Variables() *variables.Table     { return d.vars }
func (d *trailRoundDb) WithinRound(at integrations.RoundAt) integrations.RoundScope {
	return &trailRoundScope{RoundScope: d.fullRoundTestDb.WithinRound(at), parent: d}
}
func (d *trailRoundDb) RangeRecordedBefore(at time.Time, visit func(*models.Mock) bool) error {
	for _, m := range d.allMocks {
		if m != nil && !m.Spec.ReqTimestampMock.After(at) {
			if !visit(m) {
				break
			}
		}
	}
	return nil
}
func (d *trailRoundDb) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	ok := d.fullRoundTestDb.UpdateUnFilteredMock(oldMock, newMock)
	if ok && newMock != nil {
		d.pooled = append(d.pooled, newMock)
	}
	return ok
}

// TestHTTPTrailingRoundReaderAndScopeGuards exercises the production
// RoundReader learn path (readLearnPass -> learnScopeInFor and
// full_round_index verify mode), verifying ended-scope trailing learning,
// out-of-scope client request rejection on both paired and declared-noise
// paths, non-Given filtering, and recorded-before timestamp cutoffs.
func TestHTTPTrailingRoundReaderAndScopeGuards(t *testing.T) {
	const (
		testA   = "test-create-a"
		testB   = "test-other-b"
		senderA = "mock-sender-a"
		trailM  = "mock-trail-s3"
		recCID  = "550e8400-e29b-41d4-a716-446655440000"
		liveCID = "9f8886db-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
		recOWN  = "own-7c1e2a9b4d"
		liveOWN = "own-5f0d3e8a21"
		host    = "storage.example.test:9000"
	)

	t.Run("production RoundReader path pairs trailed background mock via learnScopeInFor", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		var tbl variables.Table
		tbl.KeepEnded()
		tbl.KeepRun()
		tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
		if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
			Name: "cluster_id", Value: liveCID, Recorded: recCID,
			Mock: "test case " + testA, Place: "body.id", Given: true,
		}}); !ok {
			t.Fatal("failed to bind testA Given")
		}
		tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)

		tracker.Begin()
		tracker.End()
		tracker.Begin()

		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"id":"`+recCID+`"}`))
		mTrail.TestModeInfo.Lifetime = models.LifetimeSession
		fr := newFullRoundTestDb(testB, nil, nil, []*models.Mock{mTrail})
		fr.bgPool = map[string]struct{}{trailM: {}}
		db := &trailRoundDb{
			fullRoundTestDb: fr,
			trails:          map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			allMocks:        []*models.Mock{mTrail},
			vars:            &tbl,
		}
		got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("RoundReader learnMatch = %v (miss=%+v err=%v); want %s", got, miss, err, trailM)
		}
		if db.snaps == 0 {
			t.Fatal("expected RoundReader path (RoundSnapshot) to be exercised")
		}
		if !strings.Contains(got.Spec.HTTPResp.Body, liveCID) {
			t.Fatalf("RoundReader response = %q; want %s rendered", got.Spec.HTTPResp.Body, liveCID)
		}
		if len(db.pooled) != 1 {
			t.Fatalf("RoundReader pooled updates = %d; want 1", len(db.pooled))
		}
		if _, ok := db.pooled[0].Spec.Learned()["cluster_id"]; !ok {
			t.Fatalf("RoundReader learned vars = %+v; want cluster_id", db.pooled[0].Spec.Learned())
		}
	})

	t.Run("RoundReader rejects running test client request on both paired and declared-noise trailing paths", func(t *testing.T) {
		for _, declared := range []bool{false, true} {
			label := "paired_path"
			if declared {
				label = "declared_noise_path"
			}
			t.Run(label, func(t *testing.T) {
				tracker := learn.NewTracker()
				tracker.NewSet()
				ctx := learn.WithTracker(context.Background(), tracker)
				h, n, opts := learnAmbient()
				if declared {
					n = h.newLearnNoise(opts, map[string][]string{"id": {}}, nil)
				}

				mTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recOWN+`"}`, map[string]string{"Host": host}, `{"id":"`+recOWN+`"}`))
				mTrail.TestModeInfo.Lifetime = models.LifetimeSession

				tracker.Begin()
				tracker.End()
				tracker.Begin()
				sent := time.Now()
				recReq := &models.HTTPReq{
					Method:    models.Method("POST"),
					URL:       "http://app.test/owners",
					Timestamp: mTrail.Spec.ReqTimestampMock.Add(-time.Second),
					Header:    map[string]string{"Content-Type": "application/json"},
					Body:      `{"id":"` + recOWN + `"}`,
				}
				liveCase := *recReq
				liveCase.Body = `{"id":"` + liveOWN + `"}`
				liveCase.Timestamp = sent
				tracker.SetCases([]learn.ClientCase{{Name: "post-owners-u", Req: recReq}})
				if !tracker.Incoming(&liveCase, "", sent) {
					t.Fatal("incoming client test request did not pair")
				}

				fr := newFullRoundTestDb(testB, nil, nil, []*models.Mock{mTrail})
				fr.bgPool = map[string]struct{}{trailM: {}}
				db := &trailRoundDb{
					fullRoundTestDb: fr,
					trails:          map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
					allMocks:        []*models.Mock{mTrail},
				}
				in := liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveOWN+`"}`)
				in.arrived = sent.Add(2 * time.Millisecond)
				got, miss, err := h.learnMatch(ctx, in, db, n, opts)
				if err != nil {
					t.Fatalf("learnMatch error: %v", err)
				}
				if declared {
					if got == nil {
						t.Fatalf("declared-noise exact call missed: %+v", miss)
					}
					var learnedCount int
					for _, pm := range db.pooled {
						learnedCount += len(pm.Spec.Learned()) + len(pm.Spec.LearnedBinds())
					}
					if strings.Contains(got.Spec.HTTPResp.Body, liveOWN) || learnedCount != 0 {
						t.Fatalf("FALSE PASS: declaredPlan learned from running test U's client request: body=%q learnedCount=%d", got.Spec.HTTPResp.Body, learnedCount)
					}
					return
				}
				if got != nil || miss == nil || len(db.pooled) != 0 {
					t.Fatalf("FALSE PASS: paired trailing call learned from running test U's client request: got=%v miss=%+v pooled=%+v", got, miss, db.pooled)
				}
			})
		}
	})

	t.Run("givenBindingsFor ignores non-Given ended bindings of trailed test", func(t *testing.T) {
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		var tbl variables.Table
		tbl.KeepEnded()
		tbl.KeepRun()
		tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
		// Bind a non-Given variable (Given: false) from an unlisted mock.
		if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
			Name: "sess_id", Value: liveCID, Recorded: recCID,
			Mock: "mock-unlisted", Place: "body.id", Given: false,
		}}); !ok {
			t.Fatal("failed to bind non-Given in testA")
		}
		tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)

		tracker.Begin()
		tracker.End()
		tracker.Begin()

		mA := learnRecorded(senderA, 3*time.Second, "POST", "http://api.test/clusters", `{"id":"`+recCID+`"}`, nil, `{"ok":true}`)
		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "POST", "http://"+host+"/cleanup", `{"id":"`+recCID+`"}`, map[string]string{"Host": host}, `{"ok":true}`))
		base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}}, observe: tracker.ServedMock}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{mA, mTrail},
			bgRules:  true,
			vars:     &tbl,
		}
		got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://"+host+"/cleanup", `{"id":"`+liveCID+`"}`), db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch error: %v", err)
		}
		if got != nil || miss == nil || len(base.pooled) != 0 {
			t.Fatalf("FALSE PASS: non-Given ended binding treated as Given: got=%v miss=%+v pooled=%+v", got, miss, base.pooled)
		}
	})

	t.Run("trailRecordedOf excludes recordings timestamped after the trailing call", func(t *testing.T) {
		const (
			recNonce  = "nonce-111122223333"
			liveNonce = "nonce-999988887777"
		)
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "GET", "http://"+host+"/artifact-bucket/?nonce="+recNonce, "", map[string]string{"Host": host}, `{"ok":true}`))
		mTrail.Spec.HTTPReq.URLParams = map[string]string{"nonce": recNonce}
		// mLater is recorded AFTER mTrail (15s > 8s) and holds recNonce: must NOT be visited.
		mLater := learnRecorded("mock-later", 15*time.Second, "POST", "http://api.test/later", `{"nonce":"`+recNonce+`"}`, nil, `{"ok":true}`)

		tracker.Begin()
		tracker.End()

		base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}}, observe: tracker.ServedMock}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: []*models.Mock{mTrail, mLater},
			bgRules:  true,
		}
		// Verify trailRecordedOf directly passes paired.Spec.ReqTimestampMock as cutoff.
		recVisit, why := trailRecordedOf(db, mTrail, learn.Trail{Test: testA, Mocks: []string{senderA}})
		if why != "" || recVisit == nil {
			t.Fatalf("trailRecordedOf = (visitorNil=%v, %q); want visitor", recVisit == nil, why)
		}
		var seen []string
		if err := recVisit(func(m *models.Mock) bool {
			seen = append(seen, m.Name)
			return true
		}); err != nil {
			t.Fatalf("trailRecordedOf visitor error: %v", err)
		}
		if slices.Contains(seen, mLater.Name) {
			t.Fatalf("trailRecordedOf visited recording timestamped after paired mock: %v", seen)
		}
		got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://"+host+"/artifact-bucket/?nonce="+liveNonce, ""), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("trailRecordedOf cutoff refused trailing call: got=%v miss=%+v err=%v", got, miss, err)
		}
		if len(base.pooled) != 1 || base.pooled[0].Spec.ReqBodyNoise["url.query.nonce"] == nil {
			t.Fatalf("expected url.query.nonce learned as noise; pooled=%+v", base.pooled)
		}
	})

	t.Run("full-round fast path and ExactViewVerify agree on trailed pool recording", func(t *testing.T) {
		wasVerify := integrations.ExactViewVerify.Load()
		integrations.ExactViewVerify.Store(true)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })

		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()
		opts.LearnPool = true

		tracker.Begin()
		tracker.End()

		mTrail := reusable(learnRecorded(trailM, 8*time.Second, "GET", "http://"+host+"/artifact-bucket/?ok=1", "", map[string]string{"Host": host}, `{"ok":true}`))
		mTrail.Spec.HTTPReq.URLParams = map[string]string{"ok": "1"}
		mTrail.TestModeInfo.Lifetime = models.LifetimeSession
		fr := newFullRoundTestDb("", nil, nil, []*models.Mock{mTrail})
		fr.bgPool = map[string]struct{}{trailM: {}}
		db := &trailRoundDb{
			fullRoundTestDb: fr,
			trails:          map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			allMocks:        []*models.Mock{mTrail},
		}
		got, miss, err := h.learnMatch(ctx, liveReq("GET", "http://"+host+"/artifact-bucket/?ok=1", ""), db, n, opts)
		if err != nil || got == nil || got.Name != trailM {
			t.Fatalf("full-round verify on trailed recording = %v (miss=%+v err=%v); want %s", got, miss, err, trailM)
		}
	})
}

// TestHTTPTrailingLearnWithEarlierTestRanCalls verifies that trailing HTTP
// learning in a later test window succeeds when an earlier unrelated test left
// ranCalls entries (Payload.ordered == true, !Payload.Read()) that trailEarlier
// demotes by clearing Run, while still refusing values that originated only in
// that demoted earlier test (without tripping learn.RawOf).
func TestHTTPTrailingLearnWithEarlierTestRanCalls(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const (
		testA    = "test-create-a"
		testB    = "test-other-b"
		sender0  = "mock-t0-other"
		senderA  = "mock-t-sender"
		trailM   = "mock-trail-http"
		recProj  = "proj-zeta-0001"
		liveProj = "proj-omega-9999"
		recCID   = "550e8400-e29b-41d4-a716-446655440000"
		liveCID  = "9f8886db-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
		recAuth  = "Bearer tok-alpha-11111111"
		liveAuth = "Bearer tok-beta-22222222"
		host     = "storage.example.test:9000"
	)

	makeTrailMock := func(rawURL string, params map[string]string) *models.Mock {
		m := reusable(learnRecorded(trailM, 8*time.Second, "GET", rawURL, "",
			map[string]string{"Host": host, "Authorization": recAuth}, `{"ok":true}`))
		m.Spec.HTTPReq.URLParams = params
		return m
	}

	setupEarlierAndTrailed := func(t *testing.T, withGiven bool) (*HTTP, learnNoise, models.OutgoingOptions, *learn.Tracker, context.Context, *variables.Table, []*models.Mock) {
		t.Helper()
		tracker := learn.NewTracker()
		tracker.NewSet()
		ctx := learn.WithTracker(context.Background(), tracker)
		h, n, opts := learnAmbient()

		m0 := learnRecorded(sender0, 1*time.Second, "POST", "http://api.test/projects", `{"project":"`+recProj+`"}`, nil, `{"ok":true}`)
		mA := learnRecorded(senderA, 3*time.Second, "POST", "http://api.test/clusters", `{"id":"`+recCID+`"}`, nil, `{"ok":true}`)

		// Earlier unrelated test T0: produces a real ranCalls entry with
		// Payload.ordered == true and !Payload.Read().
		tracker.Begin()
		db0 := &learnDb{perTest: []*models.Mock{m0}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/projects", `{"project":"`+liveProj+`"}`), db0, n, opts); err != nil || got == nil {
			t.Fatalf("earlier test T0 sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		// Trailed test T: sends mA (in tr.Mocks) and optionally binds a Given.
		var tbl *variables.Table
		if withGiven {
			tbl = &variables.Table{}
			tbl.KeepEnded()
			tbl.KeepRun()
			tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
			if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
				Name: "cluster_id", Value: liveCID, Recorded: recCID,
				Mock: "test case " + testA, Place: "body.id", Given: true,
			}}); !ok {
				t.Fatal("failed to bind testA Given")
			}
			tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)
		}

		tracker.Begin()
		dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
		if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCID+`"}`), dbA, n, opts); err != nil || got == nil {
			t.Fatalf("trailed test T sender failed: got=%v miss=%+v err=%v", got, miss, err)
		}
		tracker.End()

		// Later test U window begins.
		tracker.Begin()
		return h, n, opts, tracker, ctx, tbl, []*models.Mock{m0, mA}
	}

	t.Run("trailed call succeeds in later test window despite earlier test ranCalls", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			withGiven bool
		}{
			{"given_id_and_drifted_auth_header", true},
			{"sender_mock_id_and_drifted_auth_header", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, n, opts, tracker, ctx, tbl, earlierMocks := setupEarlierAndTrailed(t, tc.withGiven)
				recURL := "http://" + host + "/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/" + recCID + "/"
				mTrail := makeTrailMock(recURL, map[string]string{
					"list-type": "2",
					"prefix":    "org.example/checkpoints/" + recCID + "/",
				})
				base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}}, observe: tracker.ServedMock}
				db := &trailLearnDb{
					learnDb:  base,
					trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
					bgNames:  map[string]bool{trailM: true},
					allMocks: append(earlierMocks, mTrail),
					bgRules:  true,
					vars:     tbl,
				}
				call := live("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveCID+"/", "",
					map[string]string{"Host": host, "Authorization": liveAuth})
				got, miss, err := h.learnMatch(ctx, call, db, n, opts)
				if err != nil {
					t.Fatalf("learnMatch error: %v", err)
				}
				if got == nil || got.Name != trailM {
					t.Fatalf("learnMatch = %v (miss=%+v); want %s", got, miss, trailM)
				}
				if len(base.pooled) != 1 {
					t.Fatalf("pooled updates = %d; want 1", len(base.pooled))
				}
				if base.pooled[0].Spec.ReqBodyNoise["header.authorization"] == nil {
					t.Fatalf("expected header.authorization learned as noise; noise=%+v", base.pooled[0].Spec.ReqBodyNoise)
				}
				foundPrefix := false
				for _, v := range base.pooled[0].Spec.Learned() {
					if v.Recorded == recCID && slices.Equal(v.Use, []string{"url.query.prefix|urltoken.3"}) {
						foundPrefix = true
					}
				}
				if !foundPrefix {
					t.Fatalf("expected url.query.prefix|urltoken.3 learned; vars=%+v", base.pooled[0].Spec.Learned())
				}
			})
		}
	})

	t.Run("value originating only in demoted earlier test T0 is refused without learn.RawOf", func(t *testing.T) {
		h, n, opts, tracker, ctx, tbl, earlierMocks := setupEarlierAndTrailed(t, true)
		recURL := "http://" + host + "/artifact-bucket/?list-type=2&project=" + recProj + "&prefix=org.example/checkpoints/" + recCID + "/"
		mTrail := makeTrailMock(recURL, map[string]string{
			"list-type": "2",
			"project":   recProj,
			"prefix":    "org.example/checkpoints/" + recCID + "/",
		})
		base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrail}}, observe: tracker.ServedMock}
		db := &trailLearnDb{
			learnDb:  base,
			trails:   map[string]learn.Trail{trailM: {Test: testA, Mocks: []string{senderA}}},
			bgNames:  map[string]bool{trailM: true},
			allMocks: append(earlierMocks, mTrail),
			bgRules:  true,
			vars:     tbl,
		}
		call := live("GET", "http://"+host+"/artifact-bucket/?list-type=2&project="+liveProj+"&prefix=org.example/checkpoints/"+liveCID+"/", "",
			map[string]string{"Host": host, "Authorization": liveAuth})
		got, miss, err := h.learnMatch(ctx, call, db, n, opts)
		if err != nil {
			t.Fatalf("learnMatch error: %v", err)
		}
		if got != nil || miss == nil || len(base.pooled) != 0 {
			t.Fatalf("FALSE PASS: value from demoted earlier test T0 was served or learned: got=%v miss=%+v pooled=%+v", got, miss, base.pooled)
		}
		if strings.Contains(miss.res.Why, "learn.RawOf") {
			t.Fatalf("refusal tripped learn.RawOf instead of earlier-test evidence: %q", miss.res.Why)
		}
	})
}

type trailConsumeTrackDb struct {
	*trailLearnDb
	markUsed []string
	deleted  []string
	updated  []string
}

func (d *trailConsumeTrackDb) MarkMockAsUsed(m models.Mock) bool {
	d.markUsed = append(d.markUsed, m.Name)
	return true
}

func (d *trailConsumeTrackDb) DeleteFilteredMock(m models.Mock) bool {
	d.deleted = append(d.deleted, m.Name)
	return d.trailLearnDb.DeleteFilteredMock(m)
}

func (d *trailConsumeTrackDb) UpdateUnFilteredMock(old, new *models.Mock) bool {
	d.updated = append(d.updated, old.Name)
	return d.trailLearnDb.UpdateUnFilteredMock(old, new)
}

// TestHTTPTrailingConsecutiveTestsConsumeOwnTrailingMock verifies that once an
// HTTP trailing worker recording is served and learned on its trailed test,
// subsequent tests pair and consume their own trailing recordings rather than
// re-pairing the first test's trailing recording, and that consumeWithInner
// never takes the reusable MarkMockAsUsed shortcut for a trailing recording.
func TestHTTPTrailingConsecutiveTestsConsumeOwnTrailingMock(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const (
		testA     = "test-create-a"
		testB     = "test-create-b"
		senderA   = "mock-sender-a"
		senderB   = "mock-sender-b"
		trailA    = "mock-trail-a"
		trailB    = "mock-trail-b"
		recCIDA   = "11223344-5566-4778-899a-bbccddeeff01"
		liveCIDA  = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		recCIDB   = "99887766-4433-4211-90ab-cdef01234567"
		liveCIDB  = "f0e1d2c3-b4a5-4987-a654-3210fedcba98"
		recAuthA  = "Bearer tok-alpha-11111111"
		liveAuthA = "Bearer tok-gamma-33333333"
		recAuthB  = "Bearer tok-beta-22222222"
		liveAuthB = "Bearer tok-delta-44444444"
		host      = "storage.example.test:9000"
	)

	makeTrailMock := func(name string, at time.Duration, cid, auth string, cursorSaturate bool) *models.Mock {
		rawURL := "http://" + host + "/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/" + cid + "/"
		m := learnRecorded(name, at, "GET", rawURL, "", map[string]string{"Host": host, "Authorization": auth}, `{"ok":true}`)
		m.Spec.HTTPReq.URLParams = map[string]string{
			"list-type": "2",
			"prefix":    "org.example/checkpoints/" + cid + "/",
		}
		if cursorSaturate {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		} else {
			m = reusable(m)
		}
		return m
	}

	for _, tc := range []struct {
		name           string
		cursorSaturate bool
	}{
		{"reusable_session_trailing_mocks", false},
		{"per_test_cursor_saturate_trailing_mocks", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := learn.NewTracker()
			tracker.NewSet()
			ctx := learn.WithTracker(context.Background(), tracker)
			h, n, opts := learnAmbient()

			mA := learnRecorded(senderA, 1*time.Second, "POST", "http://api.test/clusters", `{"id":"`+recCIDA+`"}`, nil, `{"ok":true}`)
			mB := learnRecorded(senderB, 5*time.Second, "POST", "http://api.test/clusters", `{"id":"`+recCIDB+`"}`, nil, `{"ok":true}`)
			mTrailA := makeTrailMock(trailA, 3*time.Second, recCIDA, recAuthA, tc.cursorSaturate)
			mTrailB := makeTrailMock(trailB, 7*time.Second, recCIDB, recAuthB, tc.cursorSaturate)

			var tbl variables.Table
			tbl.KeepEnded()
			tbl.KeepRun()

			// Test A runs and emits its trailing HTTP call.
			tbl.StartOpeningTest(testA, func() {}, nil, nil, nil)
			if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
				Name: "cid_a", Value: liveCIDA, Recorded: recCIDA,
				Mock: "test case " + testA, Place: "body.id", Given: true,
			}}); !ok {
				t.Fatal("failed to bind testA Given")
			}
			tracker.Begin()
			dbA := &learnDb{perTest: []*models.Mock{mA}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCIDA+`"}`), dbA, n, opts); err != nil || got == nil {
				t.Fatalf("testA sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}
			tracker.End()

			base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mTrailA, mTrailB}}, observe: tracker.ServedMock}
			tdb := &trailConsumeTrackDb{
				trailLearnDb: &trailLearnDb{
					learnDb: base,
					trails: map[string]learn.Trail{
						trailA: {Test: testA, Mocks: []string{senderA}},
						trailB: {Test: testB, Mocks: []string{senderB}},
					},
					bgNames:  map[string]bool{trailA: true, trailB: true},
					allMocks: []*models.Mock{mA, mTrailA, mB, mTrailB},
					bgRules:  true,
					vars:     &tbl,
				},
			}

			// Test B opens; test A's trailing call lands in test B's window first.
			tbl.StartOpeningTest(testB, func() {}, nil, nil, nil)
			if _, _, _, ok := tbl.BindAll(tbl.Gen(), []variables.Binding{{
				Name: "cid_b", Value: liveCIDB, Recorded: recCIDB,
				Mock: "test case " + testB, Place: "body.id", Given: true,
			}}); !ok {
				t.Fatal("failed to bind testB Given")
			}
			tracker.Begin()
			dbB := &learnDb{perTest: []*models.Mock{mB}, observe: tracker.ServedMock}
			if got, miss, err := h.learnMatch(ctx, liveReq("POST", "http://api.test/clusters", `{"id":"`+liveCIDB+`"}`), dbB, n, opts); err != nil || got == nil {
				t.Fatalf("testB sender failed: got=%v miss=%+v err=%v", got, miss, err)
			}

			callA := live("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveCIDA+"/", "",
				map[string]string{"Host": host, "Authorization": liveAuthA})
			gotA, missA, err := h.learnMatch(ctx, callA, tdb, n, opts)
			if err != nil || gotA == nil || gotA.Name != trailA {
				t.Fatalf("testA trailing call = %v (miss=%+v err=%v); want %s", gotA, missA, err, trailA)
			}
			if len(tdb.markUsed) != 0 {
				t.Fatalf("trailing recording took MarkMockAsUsed shortcut: %v", tdb.markUsed)
			}

			// Test B's trailing call must pair mock-trail-B (never re-pair mock-trail-A).
			callB := live("GET", "http://"+host+"/artifact-bucket/?list-type=2&prefix=org.example/checkpoints/"+liveCIDB+"/", "",
				map[string]string{"Host": host, "Authorization": liveAuthB})
			gotB, missB, err := h.learnMatch(ctx, callB, tdb, n, opts)
			if err != nil || gotB == nil || gotB.Name != trailB {
				t.Fatalf("testB trailing call = %v (miss=%+v err=%v); want %s (must not re-pair %s)", gotB, missB, err, trailB, trailA)
			}
			if len(tdb.markUsed) != 0 {
				t.Fatalf("trailing recordings took MarkMockAsUsed shortcut: %v", tdb.markUsed)
			}
		})
	}

	t.Run("non-trailing cursor-saturate worker mock still uses MarkMockAsUsed", func(t *testing.T) {
		h := newHTTP()
		mNonTrail := makeTrailMock("mock-worker-poll", 2*time.Second, recCIDA, recAuthA, true)
		base := &learnDb{mockMemDb: mockMemDb{mocks: []*models.Mock{mNonTrail}}}
		tdb := &trailConsumeTrackDb{
			trailLearnDb: &trailLearnDb{
				learnDb: base,
				trails:  map[string]learn.Trail{},
			},
		}
		ctx := context.WithValue(context.Background(), ownedKey{}, func(*models.Mock) bool { return false })
		if !h.consumeWith(ctx, mNonTrail, tdb, func(*models.MockSpec) {}) {
			t.Fatal("consumeWith returned false for non-trailing worker mock")
		}
		if !slices.Equal(tdb.markUsed, []string{"mock-worker-poll"}) {
			t.Fatalf("markUsed = %v; want [mock-worker-poll]", tdb.markUsed)
		}
	})
}
