package http

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
)

const (
	guardRecA   = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
	guardRecB   = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
	guardSeeded = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
	guardLiveX  = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	guardLiveY  = "11223344-5566-4777-8888-99aabbccddee"
)

func guardStore(m *models.Mock) *models.Mock {
	m.Spec.HTTPReq.Header["Host"] = "store"
	return m
}

type sourcedVarDb struct {
	*varDb
	sources  map[string][]models.DeclaredSource
	timeForm bool
}

func (d sourcedVarDb) SourcesOf(mock string) []models.DeclaredSource { return d.sources[mock] }
func (d sourcedVarDb) TimeForm() bool                                { return d.timeForm }

var (
	_ integrations.DeclaredSourcesOf = sourcedVarDb{}
	_ integrations.TimeFormReader    = sourcedVarDb{}
)

// Reusing an existing entity id served earlier in replay answers for a fresh
// uuid4 variable must be refused by the pre-check with the serving mock named.
func TestHTTPUUID4BindOfServedAnswerIDIsRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	list := guardStore(at(varMock("mock-list", "GET", "http://store/apps", "", 200, `{"apps":[{"id":"`+guardSeeded+`","name":"seeded"}]}`, nil), 1))
	create := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`","name":"new"}`, 201, `{"ok":true}`,
		models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 2))
	db := &varDb{perTest: []*models.Mock{list, create}}
	db.table.Start(nil)
	h := newHTTP()
	if ok, got, diag := matchVar(t, h, db, liveReq("GET", "http://store/apps", "")); !ok || got == nil || got.Name != "mock-list" {
		t.Fatalf("list: ok=%v got=%v diag=%+v; want mock-list", ok, got, diag)
	}
	ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardSeeded+`","name":"new"}`))
	if ok {
		t.Errorf("create was answered by %s binding fresh uuid4 appId to %s served earlier by mock-list", got.Name, guardSeeded)
	}
	wantProblem(t, ok, diag, "mock-list")
	if diag != nil && diag.variable != nil && strings.Contains(diag.variable.next, "keploy bug") {
		t.Errorf("served-id refusal reported as a keploy bug instead of a replay refusal: next=%q", diag.variable.next)
	}
}

// Two fresh uuid4 ids minted in one call collapsed onto one live id must be
// refused; two distinct fresh ids pass.
func TestHTTPTwoUUID4OfOneCallCollapsedIsRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	m := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`","auditId":"`+guardRecB+`"}`, 201, `{"ok":true}`,
		models.MockVariables{
			"appId":   {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4},
			"auditId": {Recorded: guardRecB, Bind: "body.auditId", Format: models.VariableFormatUUID4},
		}), 1))
	db := &varDb{perTest: []*models.Mock{m}}
	db.table.Start(nil)
	if ok, got, diag := matchVar(t, newHTTP(), db, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`","auditId":"`+guardLiveX+`"}`)); ok {
		t.Errorf("one live id %s bound to two minted ids of one call (%s)", guardLiveX, got.Name)
	} else if diag != nil && diag.variable != nil && strings.Contains(diag.variable.next, "keploy bug") {
		t.Errorf("same-call uuid4 collapse reported as keploy bug: %q", diag.variable.next)
	}
	db2 := &varDb{perTest: []*models.Mock{guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`","auditId":"`+guardRecB+`"}`, 201, `{"ok":true}`,
		models.MockVariables{
			"appId":   {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4},
			"auditId": {Recorded: guardRecB, Bind: "body.auditId", Format: models.VariableFormatUUID4},
		}), 1))}}
	db2.table.Start(nil)
	if ok, _, diag := matchVar(t, newHTTP(), db2, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`","auditId":"`+guardLiveY+`"}`)); !ok {
		t.Fatalf("control: two distinct fresh ids were refused: %+v", diag)
	}

	// Same-call canonical case-variant collapse (bind + bind) and bind + echo
	// collapse: TwoValues sees distinct strings or skips Echo, so takenOrder
	// inside holdVariables must refuse mock-create-case before selection,
	// letting a later valid candidate answer instead of selecting and failing
	// in BindAll.
	t.Run("same_call_case_variant_and_bind_echo_collapse_refused_via_takenOrder", func(t *testing.T) {
		mCase := guardStore(at(varMock("mock-create-case", "POST", "http://store/apps", `{"id":"`+guardRecA+`","auditId":"`+guardRecB+`"}`, 201, `{"ok":true}`,
			models.MockVariables{
				"appId":   {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4},
				"auditId": {Recorded: guardRecB, Bind: "body.auditId", Format: models.VariableFormatUUID4},
			}), 1))
		mFallback := guardStore(at(varMock("mock-create-fallback", "POST", "http://store/apps", `{"id":"`+guardRecA+`","auditId":"`+guardRecA+`"}`, 201, `{"ok":true}`,
			models.MockVariables{
				"appId":   {Recorded: guardRecA, Bind: "body.id"},
				"auditId": {Recorded: guardRecA, Bind: "body.auditId"},
			}), 2))
		dbCase := &varDb{perTest: []*models.Mock{mCase, mFallback}}
		dbCase.table.Start(nil)
		if ok, got, diag := matchVar(t, newHTTP(), dbCase, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`","auditId":"`+strings.ToUpper(guardLiveX)+`"}`)); !ok || got == nil || got.Name != "mock-create-fallback" {
			t.Errorf("case-variant same-call uuid4 collapse: ok=%v got=%v diag=%+v; want mock-create-case rejected in holdVariables so mock-create-fallback answers", ok, got, diag)
		}

		mEcho := guardStore(at(varMock("mock-create-echo", "POST", "http://store/apps", `{"id":"`+guardRecA+`","echoId":"`+guardRecB+`"}`, 201, `{"ok":true}`,
			models.MockVariables{
				"appId":  {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4},
				"echoId": {Recorded: guardRecB, Bind: "body.echoId", Echo: true, Format: models.VariableFormatUUID4},
			}), 1))
		dbEcho := &varDb{perTest: []*models.Mock{mEcho}}
		dbEcho.table.Start(nil)
		if ok, got, _ := matchVar(t, newHTTP(), dbEcho, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`","echoId":"`+guardLiveX+`"}`)); ok {
			t.Errorf("bind+echo same-call uuid4 collapse was served by %s", got.Name)
		}
	})
}

// Collapsing a whole uuid4 entity onto another entity bound by words must be
// refused at the pre-check with app-regression evidence, never as a keploy bug.
func TestHTTPWholeUUID4CollapsedOntoAnotherEntitysWordsIsRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	words := func(s string) []string {
		return strings.Split(s, "-")
	}
	bVars := models.MockVariables{}
	for k, w := range words(guardRecB) {
		bVars["thingId"+strconv.Itoa(k)] = models.MockVariable{Recorded: w, Bind: "body.key#" + strconv.Itoa(k+1)}
	}
	thing := guardStore(at(varMock("mock-thing", "POST", "http://store/things", `{"key":"thing:`+guardRecB+`"}`, 201, `{"ok":true}`, bVars), 1))
	app := guardStore(at(varMock("mock-app", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"ok":true}`,
		models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 2))
	db := &varDb{perTest: []*models.Mock{thing, app}}
	db.table.Start(nil)
	h := newHTTP()
	if ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/things", `{"key":"thing:`+guardLiveX+`"}`)); !ok || got == nil || got.Name != "mock-thing" {
		t.Fatalf("thing: ok=%v got=%v diag=%+v; want mock-thing", ok, got, diag)
	}
	ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`"}`))
	if ok {
		t.Fatalf("app (recorded %s) and thing (recorded %s) both bound to one live id %s, served by %s", guardRecA, guardRecB, guardLiveX, got.Name)
	}
	wantProblem(t, ok, diag, "thingId")
	if diag != nil && diag.variable != nil && strings.Contains(diag.variable.next, "keploy bug") {
		t.Errorf("words-first UUID collapse reported as a keploy bug instead of an app regression: next=%q why=%q", diag.variable.next, diag.variable.why)
	}
}

// Under mock.times: strict (timeForm off), an expiry recorded an hour after the
// creation time written as the creation time must be refused.
func TestHTTPStrictTimesExpiryWrittenAsCreationIsRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const recC, recE, live = "1796200000", "1796203600", "1796205600"
	session := guardStore(at(varMock("mock-session", "POST", "http://store/sessions", `{"createdAt":`+recC+`,"expiresAt":`+recE+`}`, 201, `{"ok":true}`,
		models.MockVariables{
			"createdAt": {Recorded: recC, Bind: "body.createdAt", Clock: []models.ClockRead{{At: t0, Res: time.Second}}},
			"expiresAt": {Recorded: recE, Bind: "body.expiresAt", Clock: []models.ClockRead{{At: t0.Add(time.Hour), Res: time.Second}}},
		}), 1))
	db := &varDb{perTest: []*models.Mock{session}}
	db.table.Start(nil)
	if ok, got, _ := matchVar(t, newHTTP(), db, liveReq("POST", "http://store/sessions", `{"createdAt":`+live+`,"expiresAt":`+live+`}`)); ok {
		t.Errorf("expiresAt (recorded 1h after createdAt) written as createdAt was served by %s", got.Name)
	}
}

// Under the time default (timeForm: true), two plain reads of now recorded 5s
// apart across calls pass when fast replay compresses them into one second,
// while an offset expiry (+1h) stays refused even under timeForm: true and
// strict times (timeForm: false) refuses the 5s gap too.
func TestHTTPClockGap_TimeFormNowPassesAndExpiryStillRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const rec1, rec2, recExp, live = "1796205600", "1796205605", "1796209200", "1796210000"

	mkCall := func(name, path, field, rec string, callAt, readAt time.Time) *models.Mock {
		m := guardStore(varMock(name, "POST", "http://store"+path, `{"`+field+`":`+rec+`}`, 201, `{"ok":true}`,
			models.MockVariables{
				field: {Recorded: rec, Bind: "body." + field, Clock: []models.ClockRead{{At: readAt, Res: time.Second}}},
			}))
		m.Spec.ReqTimestampMock = callAt
		m.Spec.ResTimestampMock = callAt.Add(time.Millisecond)
		return m
	}

	// 1. Two plain now reads 5s apart: PASS under timeForm=true, FAIL under strict.
	for _, timeForm := range []bool{true, false} {
		m1 := mkCall("mock-create", "/items", "createdAt", rec1, t0, t0)
		m2 := mkCall("mock-audit", "/audit", "auditedAt", rec2, t0.Add(5*time.Second), t0.Add(5*time.Second))
		db := timedVarDb{varDb: &varDb{perTest: []*models.Mock{m1, m2}}, timeForm: timeForm}
		db.table.Start(nil)
		h := newHTTP()
		if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/items", `{"createdAt":`+live+`}`), db, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
			t.Fatalf("timeForm=%v first call: ok=%v err=%v", timeForm, ok, err)
		}
		ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/audit", `{"auditedAt":`+live+`}`), db, nil, nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("timeForm=%v second call err: %v", timeForm, err)
		}
		if ok != timeForm {
			t.Errorf("timeForm=%v: two plain now reads 5s apart got ok=%v, want %v", timeForm, ok, timeForm)
		}
	}

	// 2. Expiry +1h after callAt: REFUSED even under timeForm=true.
	mCreate := mkCall("mock-create", "/sessions", "createdAt", rec1, t0, t0)
	mExpire := mkCall("mock-expire", "/sessions/exp", "expiresAt", recExp, t0.Add(2*time.Second), t0.Add(time.Hour))
	dbExp := timedVarDb{varDb: &varDb{perTest: []*models.Mock{mCreate, mExpire}}, timeForm: true}
	dbExp.table.Start(nil)
	h := newHTTP()
	if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/sessions", `{"createdAt":`+live+`}`), dbExp, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
		t.Fatalf("expiry test first call: ok=%v err=%v", ok, err)
	}
	if ok, got, _, err := h.match(t.Context(), liveReq("POST", "http://store/sessions/exp", `{"expiresAt":`+live+`}`), dbExp, nil, nil, nil, true, false, false, true, true); err != nil || ok {
		t.Errorf("under timeForm=true: expiry +1h written as createdAt was served by %v (ok=%v err=%v)", got, ok, err)
	}
}

// A declared offset expiry rule (+59m..+61m) or a learned non-plain Spec.Clocks
// offset must never qualify as a plain read of now under timeForm=true, while
// two declared plain clock rules recorded 5s apart may collapse into one second.
func TestHTTPClockGap_DeclaredAndSpecOffsetsAreNotPlainNow(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const rec1, rec2, recExp, live = "1796205600", "1796205605", "1796209200", "1796210000"

	// 1. Declared expiry (+59m..+61m) beside declared plain now: REFUSED.
	mCreate := guardStore(varMock("mock-create", "POST", "http://store/sessions", `{"createdAt":`+rec1+`}`, 201, `{"ok":true}`,
		models.MockVariables{"createdAt": {Recorded: rec1, Bind: "body.createdAt"}}))
	mExpire := guardStore(varMock("mock-expire", "POST", "http://store/sessions/exp", `{"expiresAt":`+recExp+`}`, 201, `{"ok":true}`,
		models.MockVariables{"expiresAt": {Recorded: recExp, Bind: "body.expiresAt"}}))
	mCreate.Spec.ReqTimestampMock, mCreate.Spec.ResTimestampMock = t0, t0.Add(time.Millisecond)
	mExpire.Spec.ReqTimestampMock, mExpire.Spec.ResTimestampMock = t0.Add(2*time.Second), t0.Add(2*time.Second+time.Millisecond)

	plainClock := &models.ClockOffset{Min: -time.Second, Res: time.Second}
	expiryClock := &models.ClockOffset{Min: 59 * time.Minute, Max: 61 * time.Minute, Res: time.Second}
	dbDecl := sourcedVarDb{
		varDb: &varDb{perTest: []*models.Mock{mCreate, mExpire}},
		sources: map[string][]models.DeclaredSource{
			"mock-create": {{Rule: "created-at", Kind: models.DeclaredSourceClock, Field: "body.createdAt", Clock: plainClock}},
			"mock-expire": {{Rule: "expires-at", Kind: models.DeclaredSourceClock, Field: "body.expiresAt", Clock: expiryClock}},
		},
		timeForm: true,
	}
	dbDecl.table.Start(nil)
	h := newHTTP()
	if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/sessions", `{"createdAt":`+live+`}`), dbDecl, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
		t.Fatalf("declared create: ok=%v err=%v", ok, err)
	}
	if ok, got, _, err := h.match(t.Context(), liveReq("POST", "http://store/sessions/exp", `{"expiresAt":`+live+`}`), dbDecl, nil, nil, nil, true, false, false, true, true); err != nil || ok {
		t.Errorf("declared expiry offset (+59m..+61m) collapsed onto createdAt was served by %v (ok=%v err=%v)", got, ok, err)
	}

	// 2. Control: two declared plain clocks recorded 5s apart PASS under timeForm=true.
	mA := guardStore(varMock("mock-a", "POST", "http://store/a", `{"createdAt":`+rec1+`}`, 201, `{"ok":true}`,
		models.MockVariables{"createdAt": {Recorded: rec1, Bind: "body.createdAt"}}))
	mB := guardStore(varMock("mock-b", "POST", "http://store/b", `{"updatedAt":`+rec2+`}`, 201, `{"ok":true}`,
		models.MockVariables{"updatedAt": {Recorded: rec2, Bind: "body.updatedAt"}}))
	mA.Spec.ReqTimestampMock, mA.Spec.ResTimestampMock = t0, t0.Add(time.Millisecond)
	mB.Spec.ReqTimestampMock, mB.Spec.ResTimestampMock = t0.Add(5*time.Second), t0.Add(5*time.Second+time.Millisecond)
	dbPlain := sourcedVarDb{
		varDb: &varDb{perTest: []*models.Mock{mA, mB}},
		sources: map[string][]models.DeclaredSource{
			"mock-a": {{Rule: "created-at", Kind: models.DeclaredSourceClock, Field: "body.createdAt", Clock: plainClock}},
			"mock-b": {{Rule: "updated-at", Kind: models.DeclaredSourceClock, Field: "body.updatedAt", Clock: plainClock}},
		},
		timeForm: true,
	}
	dbPlain.table.Start(nil)
	if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/a", `{"createdAt":`+live+`}`), dbPlain, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
		t.Fatalf("declared plain first: ok=%v err=%v", ok, err)
	}
	if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/b", `{"updatedAt":`+live+`}`), dbPlain, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
		t.Fatalf("declared plain second (5s apart): ok=%v err=%v", ok, err)
	}

	// 3. Learned non-plain Spec.Clocks offset wins over the timestamp window.
	mSpec := guardStore(varMock("mock-spec", "POST", "http://store/spec", `{"expiresAt":`+recExp+`}`, 201, `{"ok":true}`,
		models.MockVariables{"expiresAt": {Recorded: recExp, Bind: "body.expiresAt", Clock: []models.ClockRead{{At: t0.Add(-time.Second), Res: time.Second}}}}))
	mSpec.Spec.ReqTimestampMock = t0
	mSpec.Spec.Clocks = map[string]models.ClockOffset{"body.expiresAt": {Min: 59 * time.Minute, Max: 61 * time.Minute, Res: time.Second}}
	if isPlainNowClock(mSpec, "body.expiresAt", mSpec.Spec.Variables["expiresAt"].Clock, nil) {
		t.Errorf("learned non-plain Spec.Clocks offset counted as a plain read of now")
	}
}

// Spec.Clocks entries whose offset interval straddles zero (such as a jittered
// plain-now rule [-1s, 0s]) must qualify as plain reads of now (with or without
// MockVariable.Clock), while future offsets ([+59m, +60m]) and past-only
// offsets ([-2h, -1h]) remain strictly refused — both in Spec.Clocks and via
// DeclaredSourceClock even when MockVariable.Clock is near ReqTimestampMock.
func TestHTTPClockGap_JitteredSpecClockStraddlingZeroIsPlainNow(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const rec1, rec2, recOff, live = "1796205600", "1796205605", "1796209200", "1796210000"

	// 1. Direct isPlainNowClock matrix on Spec.Clocks (HTTP refuses fields
	// carrying both Spec.Variables and Spec.Clocks simultaneously on a mock, so
	// Spec.Clocks precedence is pinned directly here).
	clockReads := []models.ClockRead{{At: t0, Res: time.Second}}
	for _, tc := range []struct {
		name      string
		co        models.ClockOffset
		clockRead []models.ClockRead
		want      bool
	}{
		{name: "exact_zero_with_clock", co: models.ClockOffset{Res: time.Second}, clockRead: clockReads, want: true},
		{name: "jitter_neg1s_to_0_with_clock", co: models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}, clockRead: clockReads, want: true},
		{name: "jitter_neg1s_to_0_nil_clock", co: models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}, clockRead: nil, want: true},
		{name: "jitter_neg2s_to_pos1s", co: models.ClockOffset{Min: -2 * time.Second, Max: time.Second, Res: time.Second}, clockRead: clockReads, want: true},
		{name: "future_offset_59m_60m", co: models.ClockOffset{Min: 59 * time.Minute, Max: 60 * time.Minute, Res: time.Second}, clockRead: clockReads, want: false},
		{name: "past_only_offset_neg2h_neg1h", co: models.ClockOffset{Min: -2 * time.Hour, Max: -time.Hour, Res: time.Second}, clockRead: clockReads, want: false},
	} {
		t.Run("spec_"+tc.name, func(t *testing.T) {
			m := guardStore(varMock("mock-spec", "POST", "http://store/spec", `{"ts":`+rec1+`}`, 201, `{"ok":true}`, nil))
			m.Spec.ReqTimestampMock = t0
			m.Spec.Clocks = map[string]models.ClockOffset{"body.ts": tc.co}
			if got := isPlainNowClock(m, "body.ts", tc.clockRead, nil); got != tc.want {
				t.Errorf("isPlainNowClock(%+v, clockReads=%d) = %v, want %v", tc.co, len(tc.clockRead), got, tc.want)
			}
		})
	}

	// Spec.Clocks learned offset (+59m..+60m) must beat a declared plain rule on
	// the same field.
	t.Run("spec_clocks_offset_beats_declared_plain_rule", func(t *testing.T) {
		m := guardStore(varMock("mock-spec-over-decl", "POST", "http://store/spec", `{"ts":`+recOff+`}`, 201, `{"ok":true}`, nil))
		m.Spec.ReqTimestampMock = t0
		m.Spec.Clocks = map[string]models.ClockOffset{
			"body.ts": {Min: 59 * time.Minute, Max: 60 * time.Minute, Res: time.Second},
		}
		if isPlainNowClock(m, "body.ts", clockReads, map[string]bool{"body.ts": true}) {
			t.Errorf("Spec.Clocks offset (+59m..+60m) was overridden by declared plain rule")
		}
	})

	// A declared clock rule with nil *ClockOffset must not panic and must fail
	// closed as NOT a plain read of now under timeForm=true.
	t.Run("nil_declared_clock_fails_closed_without_panic", func(t *testing.T) {
		hNil := newHTTP()
		mA := guardStore(varMock("mock-a", "POST", "http://store/a", `{"createdAt":`+rec1+`}`, 201, `{"ok":true}`,
			models.MockVariables{"createdAt": {Recorded: rec1, Bind: "body.createdAt"}}))
		mB := guardStore(varMock("mock-b", "POST", "http://store/b", `{"updatedAt":`+rec2+`}`, 201, `{"ok":true}`,
			models.MockVariables{"updatedAt": {Recorded: rec2, Bind: "body.updatedAt"}}))
		dbNil := sourcedVarDb{
			varDb: &varDb{perTest: []*models.Mock{mA, mB}},
			sources: map[string][]models.DeclaredSource{
				"mock-a": {{Rule: "created-at", Kind: models.DeclaredSourceClock, Field: "body.createdAt", Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}},
				"mock-b": {{Rule: "updated-at", Kind: models.DeclaredSourceClock, Field: "body.updatedAt", Clock: nil}},
			},
			timeForm: true,
		}
		dbNil.table.Start(nil)
		if ok, _, _, err := hNil.match(t.Context(), liveReq("POST", "http://store/a", `{"createdAt":`+live+`}`), dbNil, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
			t.Fatalf("first call failed: ok=%v err=%v", ok, err)
		}
		if ok, _, _, err := hNil.match(t.Context(), liveReq("POST", "http://store/b", `{"updatedAt":`+live+`}`), dbNil, nil, nil, nil, true, false, false, true, true); err != nil || ok {
			t.Fatalf("nil DeclaredSource.Clock accepted compressed 5s gap: ok=%v err=%v; want refused fail-closed", ok, err)
		}
	})

	// 2. End-to-end HTTP match with DeclaredSourceClock [-1s, 0s]:
	// PASS under timeForm=true, REFUSED under strict times (timeForm=false).
	h := newHTTP()
	for _, timeForm := range []bool{true, false} {
		mA := guardStore(varMock("mock-a", "POST", "http://store/a", `{"createdAt":`+rec1+`}`, 201, `{"ok":true}`,
			models.MockVariables{"createdAt": {Recorded: rec1, Bind: "body.createdAt"}}))
		mB := guardStore(varMock("mock-b", "POST", "http://store/b", `{"updatedAt":`+rec2+`}`, 201, `{"ok":true}`,
			models.MockVariables{"updatedAt": {Recorded: rec2, Bind: "body.updatedAt"}}))
		mA.Spec.ReqTimestampMock, mA.Spec.ResTimestampMock = t0, t0.Add(time.Millisecond)
		mB.Spec.ReqTimestampMock, mB.Spec.ResTimestampMock = t0.Add(5*time.Second), t0.Add(5*time.Second+time.Millisecond)
		db := sourcedVarDb{
			varDb: &varDb{perTest: []*models.Mock{mA, mB}},
			sources: map[string][]models.DeclaredSource{
				"mock-a": {{Rule: "created-at", Kind: models.DeclaredSourceClock, Field: "body.createdAt", Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}},
				"mock-b": {{Rule: "updated-at", Kind: models.DeclaredSourceClock, Field: "body.updatedAt", Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}},
			},
			timeForm: timeForm,
		}
		db.table.Start(nil)
		if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/a", `{"createdAt":`+live+`}`), db, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
			t.Fatalf("timeForm=%v first call: ok=%v err=%v", timeForm, ok, err)
		}
		ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/b", `{"updatedAt":`+live+`}`), db, nil, nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("timeForm=%v second call err: %v", timeForm, err)
		}
		if ok != timeForm {
			t.Errorf("DeclaredSourceClock [-1s, 0s] timeForm=%v: got ok=%v, want %v", timeForm, ok, timeForm)
		}
	}

	// 3. Declared future [+59m, +60m] and past-only [-2h, -1h] offsets stay
	// REFUSED even under timeForm=true AND even when MockVariable.Clock is near callAt.
	for _, tc := range []struct {
		name string
		co   models.ClockOffset
	}{
		{name: "future_offset", co: models.ClockOffset{Min: 59 * time.Minute, Max: 60 * time.Minute, Res: time.Second}},
		{name: "past_only_offset", co: models.ClockOffset{Min: -2 * time.Hour, Max: -time.Hour, Res: time.Second}},
	} {
		t.Run("declared_"+tc.name, func(t *testing.T) {
			mD1 := guardStore(varMock("mock-d1", "POST", "http://store/d1", `{"createdAt":`+rec1+`}`, 201, `{"ok":true}`,
				models.MockVariables{"createdAt": {Recorded: rec1, Bind: "body.createdAt", Clock: []models.ClockRead{{At: t0, Res: time.Second}}}}))
			mD2 := guardStore(varMock("mock-d2", "POST", "http://store/d2", `{"offsetAt":`+recOff+`}`, 201, `{"ok":true}`,
				models.MockVariables{"offsetAt": {Recorded: recOff, Bind: "body.offsetAt", Clock: []models.ClockRead{{At: t0.Add(5 * time.Second), Res: time.Second}}}}))
			mD1.Spec.ReqTimestampMock, mD1.Spec.ResTimestampMock = t0, t0.Add(time.Millisecond)
			mD2.Spec.ReqTimestampMock, mD2.Spec.ResTimestampMock = t0.Add(5*time.Second), t0.Add(5*time.Second+time.Millisecond)
			off := tc.co
			dbDecl := sourcedVarDb{
				varDb: &varDb{perTest: []*models.Mock{mD1, mD2}},
				sources: map[string][]models.DeclaredSource{
					"mock-d1": {{Rule: "created-at", Kind: models.DeclaredSourceClock, Field: "body.createdAt", Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second}}},
					"mock-d2": {{Rule: "offset-at", Kind: models.DeclaredSourceClock, Field: "body.offsetAt", Clock: &off}},
				},
				timeForm: true,
			}
			dbDecl.table.Start(nil)
			if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/d1", `{"createdAt":`+live+`}`), dbDecl, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
				t.Fatalf("declared plain first: ok=%v err=%v", ok, err)
			}
			if ok, got, _, err := h.match(t.Context(), liveReq("POST", "http://store/d2", `{"offsetAt":`+live+`}`), dbDecl, nil, nil, nil, true, false, false, true, true); err != nil || ok {
				t.Errorf("DeclaredSourceClock %s collapsed onto createdAt: served by %v (ok=%v err=%v)", tc.name, got, ok, err)
			}
		})
	}
}

// Verify HTTP Format enforcement on both regular and echo variables without
// spinning on refusal.
func TestHTTPMintedFormat_BindAndEchoEnforceShapeAndFreshness(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	for _, echo := range []bool{false, true} {
		name := "bind"
		if echo {
			name = "echo"
		}
		t.Run(name, func(t *testing.T) {
			m := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"id":"`+guardRecA+`"}`,
				models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Answer: []string{"body.id"}, Echo: echo, Format: models.VariableFormatUUID4}}), 1))
			db := &varDb{perTest: []*models.Mock{m}}
			db.table.Start(nil)
			h := newHTTP()

			// Bad shape rejected by the pre-check (not as a keploy bug).
			ok, _, diag := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"not-a-uuid"}`))
			wantProblem(t, ok, diag, "minted value of another shape")
			if diag != nil && diag.variable != nil && strings.Contains(diag.variable.next, "keploy bug") {
				t.Errorf("bad shape reported as keploy bug: %q", diag.variable.next)
			}

			// Recorded value rejected by the pre-check.
			ok, _, diag = matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardRecA+`"}`))
			wantProblem(t, ok, diag, "minted value reused")
			if diag != nil && diag.variable != nil && strings.Contains(diag.variable.next, "keploy bug") {
				t.Errorf("recorded reuse reported as keploy bug: %q", diag.variable.next)
			}

			// Fresh v4 UUID passes.
			ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardLiveX+`"}`))
			if !ok || got == nil || !strings.Contains(got.Spec.HTTPResp.Body, guardLiveX) {
				t.Fatalf("fresh v4 UUID failed: ok=%v got=%v diag=%+v", ok, got, diag)
			}
		})
	}
}

// serveVariablesBy must treat BindAll refusals on non-race minted/format
// violations (own shape/recorded reuse, served-answer UUID, test given, or
// run-level minted value) as final (retry=false) so a pre-check disagreement
// produces a miss instead of an infinite retry loop.
func TestHTTPServeVariablesBy_NonRaceMintedRefusalIsFinalWithoutSpin(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	h := newHTTP()
	m := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"ok":true}`,
		models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 1))

	cases := []struct {
		name  string
		setup func(tb *variables.Table)
		value string
	}{
		{
			name:  "own_bad_shape",
			setup: func(tb *variables.Table) {},
			value: "not-a-uuid",
		},
		{
			name: "served_uuid",
			setup: func(tb *variables.Table) {
				tb.NoteServedUUIDs("mock-list", `{"id":"`+guardSeeded+`"}`)
			},
			value: guardSeeded,
		},
		{
			name: "test_given",
			setup: func(tb *variables.Table) {
				tb.Start([]variables.Binding{{Name: "given_id", Value: guardLiveX, Recorded: guardRecB, Given: true, Mock: "test-1", Place: "test.req"}})
			},
			value: guardLiveX,
		},
		{
			name: "run_level_minted_from_prior_test",
			setup: func(tb *variables.Table) {
				tb.Start(nil)
				if _, _, _, ok := tb.BindAll(tb.Gen(), []variables.Binding{{
					Name: "earlierId", Value: guardLiveY, Recorded: guardRecB, Mock: "mock-prior", Place: "body.id", Format: models.VariableFormatUUID4,
				}}); !ok {
					t.Fatal("failed to seed prior minted binding")
				}
				// Next test scope: earlierId leaves vals, but stays in run-level minted.
				tb.Start(nil)
			},
			value: guardLiveY,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tb := &variables.Table{}
			tb.Start(nil)
			tc.setup(tb)
			hit := &varHit{
				mock:  m,
				table: tb,
				gen:   tb.Gen(),
				saw:   map[string]string{},
				local: map[string]variables.Binding{},
				binds: []variables.Binding{{
					Name: "appId", Value: tc.value, Recorded: guardRecA, Mock: m.Name, Place: "body.id", Format: models.VariableFormatUUID4,
				}},
			}
			consumed := false
			_, problem, retry, err := h.serveVariablesBy(hit, nil, func(*models.Mock) bool { consumed = true; return true }, nil, unreadPlaces)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if consumed {
				t.Fatal("refused bind must not consume mock")
			}
			if retry {
				t.Errorf("serveVariablesBy returned retry=true for non-race refusal %s; would spin forever", tc.name)
			}
			if problem == nil {
				t.Errorf("serveVariablesBy returned nil problem for non-race refusal %s", tc.name)
			} else if tc.name == "own_bad_shape" {
				if !strings.Contains(problem.next, "keploy bug") {
					t.Errorf("own_bad_shape disagreement next = %q; want keploy bug wording", problem.next)
				}
			} else {
				if strings.Contains(problem.next, "keploy bug") {
					t.Errorf("%s reported as keploy bug instead of app reuse: next=%q", tc.name, problem.next)
				}
				if !strings.Contains(problem.why, "minted value reused:") {
					t.Errorf("%s why = %q; want minted value reused wording", tc.name, problem.why)
				}
			}
		})
	}
}

type servedLearnDb struct {
	learnDb
	table variables.Table
}

func (d *servedLearnDb) Variables() *variables.Table { return &d.table }

// Served v4 UUIDs must be noted across every HTTP serve path — learned-noise
// matches (learnedMatch), once-chain next matches (chainNext), and response
// headers (Location) — while diagnostic non-consuming reads (ownCall) must not
// note unserved ids.
func TestHTTPServedUUIDs_LearnedNoiseChainNextHeaderAndDiagnosticSafety(t *testing.T) {
	t.Run("learnedMatch notes served UUID", func(t *testing.T) {
		h, n, _ := learnOn(t)
		list := learnRecorded("mock-list", 0, "GET", "/apps", "", map[string]string{"X-Trace": "t1"}, `{"apps":[{"id":"`+guardSeeded+`","name":"seeded"}]}`)
		list.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": {}}
		create := learnRecorded("mock-create", time.Second, "POST", "/apps", `{"id":"`+guardRecA+`","name":"new"}`, nil, `{"ok":true}`)
		create.Spec.Variables = models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}
		db := &servedLearnDb{learnDb: learnDb{perTest: []*models.Mock{list, create}}}
		db.table.Start(nil)

		served, err := h.learnedMatch(t.Context(), live("GET", "/apps", "", map[string]string{"X-Trace": "t9"}), db, n, models.OutgoingOptions{})
		if err != nil || served == nil || served.Name != "mock-list" {
			t.Fatalf("learnedMatch: served=%v err=%v; want mock-list", served, err)
		}
		if ok, got, _, err := h.match(t.Context(), live("POST", "/apps", `{"id":"`+guardSeeded+`","name":"new"}`, nil), db, nil, nil, nil, true, false, false, true, true); err != nil || ok {
			t.Errorf("learnedMatch served id reused: ok=%v got=%v err=%v; want refused", ok, got, err)
		}
	})

	t.Run("chainNext notes served UUID", func(t *testing.T) {
		h, _, _ := learnOn(t)
		nextMock := learnRecorded("mock-next", 0, "GET", "/poll", "", nil, `{"id":"`+guardSeeded+`"}`)
		create := learnRecorded("mock-create", time.Second, "POST", "/apps", `{"id":"`+guardRecA+`"}`, nil, `{"ok":true}`)
		create.Spec.Variables = models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}
		db := &servedLearnDb{learnDb: learnDb{perTest: []*models.Mock{nextMock, create}}}
		db.table.Start(nil)

		served, err := h.chainNext(t.Context(), live("GET", "/poll", "", nil), db, chainCall{next: "mock-next", series: "s1"}, h.newStrictNoise(nil, nil, nil), func() bool { return false })
		if err != nil || served == nil || served.Name != "mock-next" {
			t.Fatalf("chainNext: served=%v err=%v; want mock-next", served, err)
		}
		if ok, got, _, err := h.match(t.Context(), live("POST", "/apps", `{"id":"`+guardSeeded+`"}`, nil), db, nil, nil, nil, true, false, false, true, true); err != nil || ok {
			t.Errorf("chainNext served id reused: ok=%v got=%v err=%v; want refused", ok, got, err)
		}
	})

	t.Run("Location response header notes served UUID", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		verifyOff(t)
		redir := guardStore(at(varMock("mock-redirect", "POST", "http://store/redirect", "", 302, "", nil), 1))
		redir.Spec.HTTPResp.Header = map[string]string{"Location": "http://store/apps/" + guardSeeded}
		create := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"ok":true}`,
			models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 2))
		db := &varDb{perTest: []*models.Mock{redir, create}}
		db.table.Start(nil)
		h := newHTTP()
		if ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/redirect", "")); !ok || got == nil || got.Name != "mock-redirect" {
			t.Fatalf("redirect: ok=%v got=%v diag=%+v", ok, got, diag)
		}
		ok, got, diag := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardSeeded+`"}`))
		if ok {
			t.Errorf("Location header UUID reused: served by %s", got.Name)
		}
		wantProblem(t, ok, diag, "mock-redirect")
	})

	t.Run("diagnostic answeredMatch read does not note unserved UUID", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		verifyOff(t)
		list := guardStore(at(varMock("mock-list", "GET", "http://store/apps", "", 200, `{"id":"`+guardSeeded+`"}`, nil), 1))
		db := &varDb{perTest: []*models.Mock{list}}
		db.table.Start(nil)
		h := newHTTP()
		if !h.answeredMatch(t.Context(), liveReq("GET", "http://store/apps", ""), db, nil, nil, nil, true, false, false, true)([]*models.Mock{list}) {
			t.Fatal("answeredMatch returned false for exact matching mock")
		}
		b := variables.Binding{Name: "appId", Value: guardSeeded, Recorded: guardRecA, Mock: "mock-create", Place: "body.id", Format: models.VariableFormatUUID4}
		if why, _ := db.table.MintedWhy(b, nil); why != "" {
			t.Errorf("diagnostic answeredMatch noted unserved UUID into table: %q", why)
		}
	})

	t.Run("spilled HTTP mock claim notes hydrated UUID without poisoning notedMocks", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		verifyOff(t)
		spilled := guardStore(at(varMock("mock-http-spilled", "GET", "http://store/apps", "", 200, "", nil), 1))
		spilled.Spec.HTTPResp = nil
		spilled.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + guardSeeded + `"}`}, nil, nil
		})
		create := guardStore(at(varMock("mock-create", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"ok":true}`,
			models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 2))
		db := &varDb{perTest: []*models.Mock{spilled, create}}
		db.table.Start(nil)
		h := newHTTP()
		served, claimed, err := h.claim(t.Context(), spilled, db, nil, nil)
		if err != nil || !claimed || served == nil || served.Spec.HTTPResp == nil {
			t.Fatalf("claim(spilled) = (%v, %v, %v); want hydrated served mock", served, claimed, err)
		}
		if ok, got, _ := matchVar(t, h, db, liveReq("POST", "http://store/apps", `{"id":"`+guardSeeded+`"}`)); ok {
			t.Errorf("reusing UUID from hydrated spilled HTTP mock was served by %s", got.Name)
		}
	})

	t.Run("spilled HTTP variable-pass answer notes hydrated UUID", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		verifyOff(t)
		const recOwner = "11111111-2222-4333-8444-555555555555"
		bigBody := `{"id":"` + recOwner + `","ownerId":"` + guardSeeded + `","pad":"` + strings.Repeat("p", 9*1024) + `"}`
		spilled := guardStore(at(varMock("mock-var-spilled", "POST", "http://store/items", `{"id":"`+recOwner+`"}`, 201, "",
			models.MockVariables{"itemId": {Recorded: recOwner, Bind: "body.id", Answer: []string{"body.id"}, Format: models.VariableFormatUUID4}}), 1))
		spilled.Spec.HTTPResp = nil
		spilled.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 201, Body: bigBody}, nil, nil
		})
		if !spilled.HasSpilledResponse() {
			t.Fatal("setup error: spilled variable mock must report HasSpilledResponse() == true")
		}
		createAudit := guardStore(at(varMock("mock-audit", "POST", "http://store/audits", `{"auditId":"`+guardRecA+`"}`, 201, `{"ok":true}`,
			models.MockVariables{"auditId": {Recorded: guardRecA, Bind: "body.auditId", Format: models.VariableFormatUUID4}}), 2))
		db := &varDb{perTest: []*models.Mock{spilled, createAudit}}
		db.table.Start(nil)
		h := newHTTP()

		ok, served, diag := matchVar(t, h, db, liveReq("POST", "http://store/items", `{"id":"`+guardLiveX+`"}`))
		if !ok || served == nil || served.Spec.HTTPResp == nil {
			t.Fatalf("spilled variable-pass create failed: ok=%v served=%v diag=%+v", ok, served, diag)
		}
		ok, got, _ := matchVar(t, h, db, liveReq("POST", "http://store/audits", `{"auditId":"`+guardSeeded+`"}`))
		if ok {
			t.Errorf("reusing UUID served from spilled HTTP variable-pass answer was accepted by %s", got.Name)
		}
	})

	t.Run("spilled HTTP claimLearned answer notes hydrated UUID", func(t *testing.T) {
		h, _, _ := learnOn(t)
		bigBody := `{"ownerId":"` + guardSeeded + `","pad":"` + strings.Repeat("q", 9*1024) + `"}`
		spilled := learnRecorded("mock-learn-spilled", 0, "GET", "/items", "", nil, "")
		spilled.Spec.HTTPResp = nil
		spilled.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 200, Body: bigBody}, nil, nil
		})
		db := &servedLearnDb{learnDb: learnDb{perTest: []*models.Mock{spilled}}}
		db.table.Start(nil)

		served, claimed, why, err := h.claimLearned(t.Context(), spilled, db, pairing{}, nil, nil)
		if err != nil || !claimed || served == nil || served.Spec.HTTPResp == nil {
			t.Fatalf("claimLearned(spilled) = (%v, %v, %q, %v); want hydrated served mock", served, claimed, why, err)
		}
		b := variables.Binding{Name: "auditId", Value: guardSeeded, Recorded: guardRecA, Mock: "mock-audit", Place: "body.id", Format: models.VariableFormatUUID4}
		if mwhy, with := db.table.MintedWhy(b, nil); !strings.HasPrefix(mwhy, "minted value reused:") || with.Mock != "mock-learn-spilled" {
			t.Errorf("spilled claimLearned served UUID was not noted: MintedWhy=(%q, %+v)", mwhy, with)
		}
	})
}

// Reusing a recorded v4 UUID in uppercase at an HTTP Format=uuid4 bind must
// report "minted value reused:" (naming recorded reuse), never misleadingly
// claim "is not an RFC 4122 v4 UUID".
func TestHTTPMintedFormatProblem_CanonicalReuseWording(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	ins := guardStore(at(varMock("mock-ins", "POST", "http://store/apps", `{"id":"`+guardRecA+`"}`, 201, `{"ok":true}`,
		models.MockVariables{"appId": {Recorded: guardRecA, Bind: "body.id", Format: models.VariableFormatUUID4}}), 1))
	db := &varDb{perTest: []*models.Mock{ins}}
	db.table.Start(nil)
	ok, got, diag := matchVar(t, newHTTP(), db, liveReq("POST", "http://store/apps", `{"id":"`+strings.ToUpper(guardRecA)+`"}`))
	if ok {
		t.Fatalf("uppercase recorded UUID was accepted by %s", got.Name)
	}
	if diag == nil || diag.variable == nil {
		t.Fatalf("missing variable diagnostic for uppercase recorded reuse: %+v", diag)
	}
	if !strings.HasPrefix(diag.variable.why, "minted value reused:") || !strings.Contains(diag.variable.why, "recorded with there") {
		t.Fatalf("uppercase recorded reuse why = %q; want 'minted value reused: ... recorded with there'", diag.variable.why)
	}
	if strings.Contains(diag.variable.why, "is not an RFC 4122 v4 UUID") {
		t.Fatalf("uppercase recorded reuse emitted misleading shape error: %q", diag.variable.why)
	}
}

// Day-wrapping clock reads, recordings with zero ReqTimestampMock, and
// look-back cutoffs older than 2 minutes before ReqTimestampMock must never
// qualify as plain reads of now under timeForm=true.
func TestHTTPClockGap_DayZeroCallTimeAndLookbackBounds(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	verifyOff(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const recNow, recCut, live = "1796205600", "1796205300", "1796210000"

	mDay := guardStore(varMock("mock-day", "POST", "http://store/day", `{"t":"10:00:00"}`, 201, `{"ok":true}`, nil))
	mDay.Spec.ReqTimestampMock = t0
	if isPlainNowClock(mDay, "body.t", []models.ClockRead{{At: t0, Res: time.Second, Day: true}}, nil) {
		t.Errorf("day-wrapping clock read counted as plain read of now")
	}

	mNoCallAt := guardStore(varMock("mock-notime", "POST", "http://store/notime", `{"t":`+recNow+`}`, 201, `{"ok":true}`, nil))
	if isPlainNowClock(mNoCallAt, "body.t", []models.ClockRead{{At: t0, Res: time.Second}}, nil) {
		t.Errorf("recording with zero ReqTimestampMock counted as plain read of now")
	}

	// End-to-end look-back cutoff (5m before callAt) collapsed onto createdAt must be refused even under timeForm=true.
	mCreate := guardStore(varMock("mock-create", "POST", "http://store/items", `{"createdAt":`+recNow+`}`, 201, `{"ok":true}`,
		models.MockVariables{"createdAt": {Recorded: recNow, Bind: "body.createdAt", Clock: []models.ClockRead{{At: t0, Res: time.Second}}}}))
	mCutoff := guardStore(varMock("mock-cutoff", "POST", "http://store/cutoff", `{"since":`+recCut+`}`, 201, `{"ok":true}`,
		models.MockVariables{"since": {Recorded: recCut, Bind: "body.since", Clock: []models.ClockRead{{At: t0.Add(-5 * time.Minute), Res: time.Second}}}}))
	mCreate.Spec.ReqTimestampMock, mCreate.Spec.ResTimestampMock = t0, t0.Add(time.Millisecond)
	mCutoff.Spec.ReqTimestampMock, mCutoff.Spec.ResTimestampMock = t0.Add(2*time.Second), t0.Add(2*time.Second+time.Millisecond)
	db := timedVarDb{varDb: &varDb{perTest: []*models.Mock{mCreate, mCutoff}}, timeForm: true}
	db.table.Start(nil)
	h := newHTTP()
	if ok, _, _, err := h.match(t.Context(), liveReq("POST", "http://store/items", `{"createdAt":`+live+`}`), db, nil, nil, nil, true, false, false, true, true); err != nil || !ok {
		t.Fatalf("create: ok=%v err=%v", ok, err)
	}
	if ok, got, _, err := h.match(t.Context(), liveReq("POST", "http://store/cutoff", `{"since":`+live+`}`), db, nil, nil, nil, true, false, false, true, true); err != nil || ok {
		t.Errorf("5m look-back cutoff collapsed onto createdAt was accepted by %v (ok=%v err=%v)", got, ok, err)
	}
}
