package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type recordingUncertainMockDb struct {
	*mockMemDb
	recorded []models.UncertainAnswerNotice
}

func newRecordingUncertainMockDb() *recordingUncertainMockDb {
	return &recordingUncertainMockDb{
		mockMemDb: &mockMemDb{
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
	}
}

func (r *recordingUncertainMockDb) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	r.recorded = append(r.recorded, n)
}

func (r *recordingUncertainMockDb) DynamicValKnownValue(string) bool    { return false }
func (r *recordingUncertainMockDb) DynamicValRecordedValue(string) bool { return false }

func TestUncertainAnswerHTTPHelperRecording(t *testing.T) {
	db := &recordingUncertainMockDb{}
	recentPrev := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	recentNow := time.Now().UTC().Format("2006-01-02")

	// 1. Non-date values (email, OTP, keepword) record field name only — never raw values.
	recordHTTPUncertainAnswer(db, "mock-email", dynamicMatchCandidate{
		fields:        []string{"body.email"},
		recVals:       []string{"user1@example.com"},
		liveVals:      []string{"user2@example.com"},
		anyUnclear:    true,
		unclearField:  "body.email",
		unclearReason: "unclear dynamic request value",
	}, "", "")

	// 2. Clock-distance pure date choice keeps pure non-birth date values within 400 days.
	recordHTTPUncertainAnswer(db, "mock-date", dynamicMatchCandidate{
		fields:   []string{"query.date"},
		recVals:  []string{recentPrev},
		liveVals: []string{recentNow},
	}, integrations.UncertainKindDateChoice, "clock distance matched another recording")

	// 3. Birth-date field NEVER prints date values.
	recordHTTPUncertainAnswer(db, "mock-dob", dynamicMatchCandidate{
		fields:   []string{"body.dob"},
		recVals:  []string{"1990-05-14"},
		liveVals: []string{"1991-06-15"},
	}, integrations.UncertainKindDateChoice, "clock distance matched another recording")

	// 4. Uncompared places: binary body and masked URL path emit uncompared_payload.
	// Learned fields (emitNoiseDetectNoticeOnce) were judged app-made (certain)
	// and MUST emit zero uncertain notices.
	h := &HTTP{}
	u, _ := url.Parse("https://api.example.com/upload")
	h.emitBinaryBodyNoticeOnce(db, &req{method: "PUT", url: u}, &models.Mock{Name: "mock-bin"})
	h.emitMaskedPathNoticeOnce(db, &req{method: "GET", url: u}, &models.Mock{Name: "mock-masked"})
	h.emitNoiseDetectNoticeOnce(db, &req{method: "POST", url: u}, &models.Mock{Name: "mock-nd"}, map[string][]string{"body.id": {}, "body.prompt": {}})

	if len(db.recorded) != 5 {
		t.Fatalf("len(recorded) = %d, want 5 (learned fields must emit 0 notices): %+v", len(db.recorded), db.recorded)
	}
	if db.recorded[0].Kind != integrations.UncertainKindChangedValue ||
		db.recorded[0].Field != "body.email" ||
		db.recorded[0].Recorded != "" || db.recorded[0].Live != "" ||
		db.recorded[0].Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("email notice must omit raw values and use plain reason: %+v", db.recorded[0])
	}
	if db.recorded[1].Kind != integrations.UncertainKindDateChoice ||
		db.recorded[1].Field != "query.date" ||
		db.recorded[1].Recorded != recentPrev || db.recorded[1].Live != recentNow ||
		db.recorded[1].Reason != integrations.UncertainReasonDateChoice {
		t.Fatalf("unexpected date_choice notice: %+v", db.recorded[1])
	}
	if db.recorded[2].Recorded != "" || db.recorded[2].Live != "" {
		t.Fatalf("birth-date field must omit date values: %+v", db.recorded[2])
	}
	if db.recorded[3].Kind != integrations.UncertainKindUncomparedPayload || db.recorded[3].Field != "body" {
		t.Fatalf("binary body notice mismatch: %+v", db.recorded[3])
	}
	if db.recorded[4].Kind != integrations.UncertainKindUncomparedPayload || db.recorded[4].Field != "url" {
		t.Fatalf("masked path notice mismatch: %+v", db.recorded[4])
	}
}

func TestHTTPNonClockDistanceDateReasonMapsToChangedValue(t *testing.T) {
	db := &recordingUncertainMockDb{}
	recentRec := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	recentLive := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02")

	// Unrecognized date/time difference on a single recording must report
	// changed_value (never "matched another recording").
	recordHTTPUncertainAnswer(db, "mock-single-date", dynamicMatchCandidate{
		fields:        []string{"query.from"},
		recVals:       []string{recentRec},
		liveVals:      []string{recentLive},
		anyUnclear:    true,
		unclearField:  "query.from",
		unclearReason: "unrecognized date or time value",
	}, "", "")

	if len(db.recorded) != 1 {
		t.Fatalf("expected 1 notice, got %+v", db.recorded)
	}
	got := db.recorded[0]
	if got.Kind != integrations.UncertainKindChangedValue || got.Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("non-clock-distance date diff must map to changed_value, got %+v", got)
	}
	if got.Recorded != recentRec || got.Live != recentLive {
		t.Fatalf("recent non-birth dates should stay readable, got rec=%q live=%q", got.Recorded, got.Live)
	}
}

func TestHTTPLastDoorOnlyNoticesWhenUnclear(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://shop.local/v1/events")
	hdrs := nethttp.Header{
		"Host":         {"shop.local"},
		"Content-Type": {"application/json"},
	}
	t0 := time.Now().UTC().Add(-2 * time.Hour)

	// Case 1: only difference is a new UUID (app-made = certain, anyUnclear=false).
	// Last door must serve with ZERO uncertain notices.
	certainDB := newRecordingUncertainMockDb()
	certainMock := makeHTTPUnitMock("mock-certain-uuid", nethttp.MethodPost, "http://shop.local/v1/events",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		`{"request_id":"550e8400-e29b-41d4-a716-446655440000","amount":100,"sku":"book"}`,
		models.LifetimePerTest, t0)
	liveCertain := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: hdrs,
		body:   []byte(`{"request_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","amount":100,"sku":"book"}`),
	}
	liveDest := liveDestination(context.Background(), liveCertain)
	n := h.newStrictNoiseFor(context.Background(), liveCertain, nil, nil, nil)
	served, _, err := h.strictLastDoorServe(
		context.Background(), liveCertain, liveDest, []*models.Mock{certainMock},
		nil, certainDB, n, true, nil, nil,
	)
	if err != nil || served == nil {
		t.Fatalf("expected last door to serve certain UUID mock, served=%v err=%v", served, err)
	}
	if len(certainDB.recorded) != 0 {
		t.Fatalf("certain last-door serve MUST emit 0 notices, got %+v", certainDB.recorded)
	}

	// Case 2: unclear date difference (anyUnclear=true) emits changed_value via
	// recordHTTPUncertainAnswer (never "could not be compared directly").
	unclearDB := newRecordingUncertainMockDb()
	recentRec := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	recentLive := time.Now().UTC().AddDate(0, 0, -40).Format("2006-01-02")
	unclearMock := makeHTTPUnitMock("mock-unclear-date", nethttp.MethodPost, "http://shop.local/v1/events",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		`{"scheduled":"`+recentRec+`","kind":"ping"}`,
		models.LifetimePerTest, t0)
	liveUnclear := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: hdrs,
		body:   []byte(`{"scheduled":"` + recentLive + `","kind":"ping"}`),
	}
	served2, _, err2 := h.strictLastDoorServe(
		context.Background(), liveUnclear, liveDest, []*models.Mock{unclearMock},
		nil, unclearDB, n, true, nil, nil,
	)
	if err2 != nil || served2 == nil {
		t.Fatalf("expected last door to serve unclear date mock, served=%v err=%v", served2, err2)
	}
	if len(unclearDB.recorded) != 1 {
		t.Fatalf("unclear last-door serve must emit 1 notice, got %+v", unclearDB.recorded)
	}
	if unclearDB.recorded[0].Kind != integrations.UncertainKindChangedValue ||
		unclearDB.recorded[0].Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("unclear last-door notice must use changed_value, got %+v", unclearDB.recorded[0])
	}
}

func TestHTTPMarkedBodyFieldDiffNoticeLongTextOnly(t *testing.T) {
	h := &HTTP{}
	u, _ := url.Parse("https://api.example.com/chat")
	n := h.newStrictNoise(nil, map[string][]string{
		"id":                 {},
		"prompt":             {},
		"messages[].content": {},
	}, nil)

	// 1. User-marked short UUID differs -> quiet (0 notices).
	shortDB := &recordingUncertainMockDb{}
	shortMock := &models.Mock{
		Name: "mock-short-marked",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.com/chat",
				Body:   `{"id":"550e8400-e29b-41d4-a716-446655440000","model":"gpt"}`,
			},
		},
	}
	recordHTTPMarkedBodyFieldDiffs(shortDB, &req{
		method: "POST",
		url:    u,
		body:   []byte(`{"id":"660e8400-e29b-41d4-a716-446655440001","model":"gpt"}`),
	}, shortMock, n)
	if len(shortDB.recorded) != 0 {
		t.Fatalf("short marked body field must stay quiet, got %+v", shortDB.recorded)
	}

	// 2. User-marked >=5-word text differs on body.prompt and body.messages[].content
	// -> emits marked_field_diff with LongText reason and NO raw prompt text.
	longDB := &recordingUncertainMockDb{}
	longMock := &models.Mock{
		Name: "mock-long-marked",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.com/chat",
				Body:   `{"id":"id-1","prompt":"Summarize the quarterly revenue report for Q4","messages":[{"content":"Write a short release summary for customers"}]}`,
			},
		},
	}
	recordHTTPMarkedBodyFieldDiffs(longDB, &req{
		method: "POST",
		url:    u,
		body:   []byte(`{"id":"id-2","prompt":"Summarize the annual expense report for Q4","messages":[{"content":"Write a detailed engineering postmortem for today"}]}`),
	}, longMock, n)
	if len(longDB.recorded) != 2 {
		t.Fatalf("expected 2 marked long-text notices (messages[].content + prompt), got %+v", longDB.recorded)
	}
	wantFields := []string{"body.messages[].content", "body.prompt"}
	for i, wantField := range wantFields {
		got := longDB.recorded[i]
		if got.Kind != integrations.UncertainKindMarkedFieldDiff ||
			got.Reason != integrations.UncertainReasonMarkedLongText ||
			got.Field != wantField ||
			got.Recorded != "" || got.Live != "" ||
			strings.Contains(got.Reason, "revenue") || strings.Contains(got.Reason, "postmortem") {
			t.Fatalf("notice[%d] mismatch: %+v (want field %q)", i, got, wantField)
		}
	}

	// 3. End-to-end through strictServeFitsMode: marked >=5-word body.prompt
	// served via user noise emits ONE grouped notice; short marked body.id stays quiet.
	fitDB := newRecordingUncertainMockDb()
	fitMock := makeHTTPUnitMock("mock-fit-long-marked", nethttp.MethodPost, "https://api.example.com/chat",
		map[string]string{"Host": "api.example.com", "Content-Type": "application/json"},
		`{"id":"id-1","prompt":"Summarize the quarterly revenue report for Q4"}`,
		models.LifetimePerTest, time.Now().UTC().Add(-time.Hour))
	fitReq := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.example.com"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"id":"id-2","prompt":"Summarize the annual expense report for Q4"}`),
	}
	hFit := &HTTP{Logger: zap.NewNop()}
	servedFit, _, _, fitErr := hFit.strictServeFitsMode(
		context.Background(), fitReq, liveDestination(context.Background(), fitReq),
		[]*models.Mock{fitMock}, nil, fitDB, n, false, false,
	)
	if fitErr != nil || servedFit == nil {
		t.Fatalf("strictServeFitsMode failed: served=%v err=%v", servedFit, fitErr)
	}
	if len(fitDB.recorded) != 1 || fitDB.recorded[0].Kind != integrations.UncertainKindMarkedFieldDiff ||
		fitDB.recorded[0].Field != "body.prompt" || fitDB.recorded[0].Reason != integrations.UncertainReasonMarkedLongText {
		t.Fatalf("expected 1 body.prompt marked_field_diff notice from strictServeFitsMode, got %+v", fitDB.recorded)
	}

	// 4. Multiple differing >=5-word elements in messages[].content emit ONLY 1
	// notice per call (never over-counting 1 call as 3).
	multiDB := &recordingUncertainMockDb{}
	multiMock := &models.Mock{
		Name: "mock-multi-msg",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.com/chat",
				Body:   `{"messages":[{"content":"First recorded long user prompt message"},{"content":"Second recorded long user prompt message"},{"content":"Third recorded long user prompt message"}]}`,
			},
		},
	}
	recordHTTPMarkedBodyFieldDiffs(multiDB, &req{
		method: "POST",
		url:    u,
		body:   []byte(`{"messages":[{"content":"First live long user prompt message"},{"content":"Second live long user prompt message"},{"content":"Third live long user prompt message"}]}`),
	}, multiMock, n)
	if len(multiDB.recorded) != 1 || multiDB.recorded[0].Field != "body.messages[].content" || multiDB.recorded[0].Count != 1 {
		t.Fatalf("3 changed array elements in one call must emit 1 notice (count=1), got %+v", multiDB.recorded)
	}

	// 5. Marking a JSON field literally named "body" must NOT mark sibling fields.
	bodyFieldNoise := h.newStrictNoise(nil, map[string][]string{"body": {}}, nil)
	bodyFieldDB := &recordingUncertainMockDb{}
	bodyFieldMock := &models.Mock{
		Name: "mock-literal-body-key",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.com/issues",
				Body:   `{"body":"short","title":"Original title with five or more words"}`,
			},
		},
	}
	recordHTTPMarkedBodyFieldDiffs(bodyFieldDB, &req{
		method: "POST",
		url:    u,
		body:   []byte(`{"body":"short2","title":"Different title with five or more words"}`),
	}, bodyFieldMock, bodyFieldNoise)
	if len(bodyFieldDB.recorded) != 0 {
		t.Fatalf("marking field 'body' must not treat sibling 'title' as marked, got %+v", bodyFieldDB.recorded)
	}

	// 6. Reordered equal form-urlencoded repeated keys stay quiet (0 notices).
	formNoise := h.newStrictNoise(nil, map[string][]string{"tags": {}}, nil)
	formDB := &recordingUncertainMockDb{}
	formMock := &models.Mock{
		Name: "mock-form-reorder",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "https://api.example.com/form",
				Header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
				Body:   "tags=alpha&tags=bravo&tags=charlie&tags=delta&tags=echo",
			},
		},
	}
	recordHTTPMarkedBodyFieldDiffs(formDB, &req{
		method: "POST",
		url:    u,
		body:   []byte("tags=echo&tags=delta&tags=charlie&tags=bravo&tags=alpha"),
	}, formMock, formNoise)
	if len(formDB.recorded) != 0 {
		t.Fatalf("reordered equal form repeated keys must stay quiet, got %+v", formDB.recorded)
	}

	// 7. Non-exact serve door (strictLastDoorServe with certain new UUID +
	// user-marked differing >=5-word prompt) still emits the body.prompt notice.
	doorDB := newRecordingUncertainMockDb()
	doorURL, _ := url.Parse("http://shop.local/v1/chat")
	doorMock := makeHTTPUnitMock("mock-door-uuid-prompt", nethttp.MethodPost, "http://shop.local/v1/chat",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		`{"request_id":"550e8400-e29b-41d4-a716-446655440000","prompt":"Summarize the quarterly revenue report for Q4"}`,
		models.LifetimePerTest, time.Now().UTC().Add(-2*time.Hour))
	doorReq := &req{
		method: nethttp.MethodPost,
		url:    doorURL,
		header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"request_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","prompt":"Summarize the annual expense report for Q4"}`),
	}
	doorNoise := hFit.newStrictNoiseFor(context.Background(), doorReq, nil, map[string][]string{"prompt": {}}, nil)
	servedDoor, _, doorErr := hFit.strictLastDoorServe(
		context.Background(), doorReq, liveDestination(context.Background(), doorReq),
		[]*models.Mock{doorMock}, nil, doorDB, doorNoise, true, nil, nil,
	)
	if doorErr != nil || servedDoor == nil {
		t.Fatalf("strictLastDoorServe failed: served=%v err=%v", servedDoor, doorErr)
	}
	if len(doorDB.recorded) != 1 || doorDB.recorded[0].Kind != integrations.UncertainKindMarkedFieldDiff ||
		doorDB.recorded[0].Field != "body.prompt" {
		t.Fatalf("non-exact door with marked long prompt + certain UUID must emit body.prompt notice, got %+v", doorDB.recorded)
	}
}

func TestHTTPUncertainAnswer_RepeatReadNextUnusedEmitsNotice(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	u1, _ := url.Parse("http://api.example.com/items?cursor=opaque_tok_aaaa111122223333")
	u2, _ := url.Parse("http://api.example.com/items?cursor=opaque_tok_bbbb444455556666")
	m1 := makeHTTPUnitMock("repeat-read-1", nethttp.MethodGet, u1.String(),
		map[string]string{"Host": "api.example.com"}, "", models.LifetimePerTest, recAt)
	m1.TestModeInfo.Consume = models.ConsumeCursorSaturate
	m1.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"step":1}`}

	m2 := makeHTTPUnitMock("repeat-read-2", nethttp.MethodGet, u1.String(),
		map[string]string{"Host": "api.example.com"}, "", models.LifetimePerTest, recAt.Add(time.Second))
	m2.TestModeInfo.Consume = models.ConsumeCursorSaturate
	m2.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"step":2}`}

	db := newRecordingUncertainMockDb()
	h := &HTTP{Logger: zap.NewNop()}
	n := h.newStrictNoise(nil, nil, nil)

	liveReq := &req{
		method: nethttp.MethodGet,
		url:    u2,
		header: nethttp.Header{"Host": {"api.example.com"}},
	}
	liveDest := liveDestination(context.Background(), liveReq)

	// Call 1 serves repeat-read-1 via dynamicval (recording live served read + unclear notice).
	s1, _, _, err1 := h.strictServeKnown(context.Background(), liveReq, []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, db, n, true, false, false, true)
	if err1 != nil || s1 == nil || s1.Name != "repeat-read-1" {
		t.Fatalf("call 1: got served=%v err=%v, want repeat-read-1", s1, err1)
	}
	if len(db.recorded) == 0 {
		t.Fatalf("call 1 expected uncertain notice, got none")
	}
	db.recorded = nil

	// Call 2 repeats the same live read while repeat-read-2 is still unused:
	// takes the strict.go:543 app-made repeat-read branch and must emit an
	// uncertain-answer notice for repeat-read-2.
	s2, _, _, err2 := h.strictServeKnown(context.Background(), liveReq, []*models.Mock{m2}, []*models.Mock{m2}, db, n, true, false, false, true)
	if err2 != nil || s2 == nil || s2.Name != "repeat-read-2" {
		t.Fatalf("call 2: got served=%v err=%v, want repeat-read-2", s2, err2)
	}
	if len(db.recorded) != 1 || db.recorded[0].MockName != "repeat-read-2" {
		t.Fatalf("repeat-read nextUnused branch (strict.go:543) must emit 1 notice for repeat-read-2, got %+v", db.recorded)
	}
	_ = liveDest
}
