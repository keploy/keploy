package learn

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/wiremessage"
)

func mongoSectionMock(name string, reqAt, resAt time.Time, reqSection, respSection string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
			MongoRequests: []models.MongoRequest{{
				Header:  &models.MongoHeader{Opcode: wiremessage.OpMsg},
				Message: &models.MongoOpMessage{Sections: []string{reqSection}},
			}},
			MongoResponses: []models.MongoResponse{{
				Header:  &models.MongoHeader{Opcode: wiremessage.OpMsg},
				Message: &models.MongoOpMessage{Sections: []string{respSection}},
			}},
		},
	}
}

func TestMongoUnchangedFieldNeverBinds(t *testing.T) {
	t0 := oAt.Add(-5 * time.Second)

	t.Run("startup_mongo_unchanged_high_entropy_field_beside_changed_localTime_refused", func(t *testing.T) {
		reqSec := `{ SectionSingle msg: {"hello":{"$numberInt":"1"},"$db":"admin"} }`
		recResp := `{ SectionSingle msg: {"localTime":"2026-12-11T10:00:00Z","tags":"alpha9999 beta8888","ok":{"$numberDouble":"1.0"}} }`
		liveResp := `{ SectionSingle msg: {"localTime":"2026-12-11T10:05:00Z","tags":"alpha9999 beta8888","ok":{"$numberDouble":"1.0"}} }`

		recMock := mongoSectionMock("mock-hello", t0, t0.Add(time.Millisecond), reqSec, recResp)
		liveMock := mongoSectionMock("mock-hello", t0, t0.Add(time.Millisecond), reqSec, liveResp)

		raw := RawOf(recMock, true).ServedBeforeTheTest().ServedIn(1, 1).ServedLive(RawOf(liveMock, false))
		in := oInput("body.tag", "alpha9999", "beta8888", nil, []Raw{raw})
		ds := Decide(in)
		d := oWord(t, ds, "alpha9999", "beta8888")
		if d.Outcome != OutcomeRefused || d.Refusal == nil || !strings.Contains(d.Refusal.Why, "unchanged") {
			t.Fatalf("unchanged Mongo field holding both high-entropy words must be refused as unchanged, got %s", oDescribe(ds))
		}
	})

	t.Run("in_test_mongo_unchanged_ok_double_beside_changed_id_refuses_0_to_1_and_1_to_0", func(t *testing.T) {
		reqSec := `{ SectionSingle msg: {"find":"orders","filter":{},"$db":"app"} }`
		recResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"507f1f77bcf86cd799439011"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`
		liveResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"507f1f77bcf86cd799439022"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`

		recMock := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond), reqSec, recResp)
		liveMock := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond), reqSec, liveResp)
		raw := RawOf(recMock, true).ServedIn(1, 1).ServedLive(RawOf(liveMock, false))

		for _, pair := range [][2]string{{"0", "1"}, {"1", "0"}} {
			in := oInput("body.flag", pair[0], pair[1], nil, []Raw{raw})
			ds := Decide(in)
			d := oWord(t, ds, pair[0], pair[1])
			if d.Outcome != OutcomeRefused || d.Refusal == nil || !strings.Contains(d.Refusal.Why, "unchanged") {
				t.Fatalf("in-test Mongo unchanged ok:1.0 must refuse %s->%s as unchanged, got %s", pair[0], pair[1], oDescribe(ds))
			}
		}
	})

	t.Run("in_test_mongo_changed_field_still_binds", func(t *testing.T) {
		reqSec := `{ SectionSingle msg: {"find":"orders","filter":{},"$db":"app"} }`
		recResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"507f1f77bcf86cd799439011","token":"alpha9999","flag":"1"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`
		liveResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"507f1f77bcf86cd799439011","token":"beta8888","flag":"0"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`

		recMock := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond), reqSec, recResp)
		liveMock := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond), reqSec, liveResp)
		raw := RawOf(recMock, true).ServedIn(1, 1).ServedLive(RawOf(liveMock, false))

		for _, pair := range [][2]string{{"alpha9999", "beta8888"}, {"1", "0"}} {
			in := oInput("body.val", pair[0], pair[1], nil, []Raw{raw})
			ds := Decide(in)
			d := oWord(t, ds, pair[0], pair[1])
			if d.Outcome != OutcomeValue || d.From.Mock != "mock-find" {
				t.Fatalf("in-test changed Mongo field %s->%s must bind, got %s", pair[0], pair[1], oDescribe(ds))
			}
		}
	})

	t.Run("mongo_section_msgs_array_unwrapped_leaf_by_leaf", func(t *testing.T) {
		reqSec := `{ SectionSingle msg: {"insert":"items","$db":"app"} }`
		recResp := `{ SectionSingle identifier: documents , msgs: [ {"_id":"id-aaa-111","tags":"alpha9999 beta8888"} ] }`
		liveResp := `{ SectionSingle identifier: documents , msgs: [ {"_id":"id-bbb-222","tags":"alpha9999 beta8888"} ] }`

		recMock := mongoSectionMock("mock-ins", t0, t0.Add(time.Millisecond), reqSec, recResp)
		liveMock := mongoSectionMock("mock-ins", t0, t0.Add(time.Millisecond), reqSec, liveResp)
		raw := RawOf(recMock, true).ServedIn(1, 1).ServedLive(RawOf(liveMock, false))

		in := oInput("body.tag", "alpha9999", "beta8888", nil, []Raw{raw})
		ds := Decide(in)
		d := oWord(t, ds, "alpha9999", "beta8888")
		if d.Outcome != OutcomeRefused || d.Refusal == nil || !strings.Contains(d.Refusal.Why, "unchanged") {
			t.Fatalf("unchanged field inside SectionSingle msgs array must be refused as unchanged, got %s", oDescribe(ds))
		}
	})

	t.Run("past_budget_scan_path_still_detects_unchanged_field", func(t *testing.T) {
		defer func(b int64) { readerBudget = b }(readerBudget)
		readerBudget = 1

		reqSec := `{ SectionSingle msg: {"find":"orders","filter":{},"$db":"app"} }`
		recResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"id-aaa-111","tags":"alpha9999 beta8888"}]},"ok":{"$numberDouble":"1.0"}} }`
		liveResp := `{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"id-bbb-222","tags":"alpha9999 beta8888"}]},"ok":{"$numberDouble":"1.0"}} }`

		recMock := mongoSectionMock("mock-find-scan", t0, t0.Add(time.Millisecond), reqSec, recResp)
		liveMock := mongoSectionMock("mock-find-scan", t0, t0.Add(time.Millisecond), reqSec, liveResp)
		raw := RawOf(recMock, true).ServedIn(1, 1).ServedLive(RawOf(liveMock, false))

		in := oInput("body.tag", "alpha9999", "beta8888", nil, []Raw{raw})
		ds := Decide(in)
		d := oWord(t, ds, "alpha9999", "beta8888")
		if d.Outcome != OutcomeRefused || d.Refusal == nil || !strings.Contains(d.Refusal.Why, "unchanged") {
			t.Fatalf("past-budget scan path must still refuse unchanged field, got %s", oDescribe(ds))
		}
	})
}

func TestMovedFieldLinearScaling(t *testing.T) {
	t0 := oAt.Add(-5 * time.Second)
	const n = 1000
	var recItems, liveItems strings.Builder
	recItems.WriteString(`{"items":[`)
	liveItems.WriteString(`{"items":[`)
	drifts := make([]string, 0, n)
	recLeaves := make(map[string]Leaf, n)
	liveLeaves := make(map[string]Leaf, n)
	for i := 0; i < n; i++ {
		if i > 0 {
			recItems.WriteByte(',')
			liveItems.WriteByte(',')
		}
		rv := fmt.Sprintf("recid%06daaaa", i)
		lv := fmt.Sprintf("livid%06dbbbb", i)
		fmt.Fprintf(&recItems, `{"id":"%s"}`, rv)
		fmt.Fprintf(&liveItems, `{"id":"%s"}`, lv)
		p := fmt.Sprintf("body.ids.%d", i)
		drifts = append(drifts, p)
		recLeaves[p] = Leaf{Path: p, Noise: p, Value: rv, Type: String}
		liveLeaves[p] = Leaf{Path: p, Noise: p, Value: lv, Type: String}
	}
	recItems.WriteString(`]}`)
	liveItems.WriteString(`]}`)

	recMock := &models.Mock{
		Name: "mock-http-list",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: recItems.String()},
		},
	}
	liveMock := &models.Mock{
		Name: "mock-http-list",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: liveItems.String()},
		},
	}
	raw := RawOf(recMock, true).ServedIn(1, 1).ServedLive(RawOf(liveMock, false))

	before := callFieldBuilds.Load()
	ds := Decide(Input{
		Drifts:  oDrifts(),
		Drift:   drifts,
		Rec:     Shape{Leaves: recLeaves},
		Live:    Shape{Leaves: liveLeaves},
		At:      oAt,
		Arrived: oAt,
		Raw:     []Raw{raw},
		Mock:    "mock-call",
		Test:    "test-2",
		Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
	})
	builds := callFieldBuilds.Load() - before
	if len(ds) != n {
		t.Fatalf("got %d decisions, want %d", len(ds), n)
	}
	for i, d := range ds {
		if d.Outcome != OutcomeValue {
			t.Fatalf("decision %d: got %v (%s), want OutcomeValue", i, d.Outcome, oDescribe([]Decision{d}))
		}
	}
	if builds > 4 {
		t.Fatalf("expected O(1) field index builds, got %d builds for %d drifts", builds, n)
	}
}

func TestLowEntropyCrossScopeWholeScalarOnly(t *testing.T) {
	makeStartup := func(recVal, liveVal string) Input {
		earlier := oServed("mock-boot", true, true, Response, oText("body.v", recVal), liveVal, time.Millisecond)
		return oInput("body.v", recVal, liveVal, earlier, nil)
	}

	// Whole-scalar low-entropy values from startup mocks must be refused.
	for _, tc := range []struct {
		name, rec, live string
	}{
		{"digit_1_to_0", "1", "0"},
		{"digit_0_to_1", "0", "1"},
		{"digit_5_to_7", "5", "7"},
		{"bool_lower", "true", "false"},
		{"bool_title", "True", "False"},
		{"flag_t_f", "t", "f"},
		{"flag_yes_no", "yes", "no"},
		{"lone_hex_letter", "a", "b"},
		{"mixed_digit_to_hex_letter", "0", "a"},
		{"mixed_digit_to_bool", "1", "true"},
	} {
		t.Run("refused_"+tc.name, func(t *testing.T) {
			ds := Decide(makeStartup(tc.rec, tc.live))
			d := oWord(t, ds, tc.rec, tc.live)
			if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnknown {
				t.Fatalf("%s (%s->%s): got %s, want RefusalUnknown", tc.name, tc.rec, tc.live, oDescribe(ds))
			}
		})
	}

	// Single changed digit inside a longer unambiguous text, two-digit IDs,
	// and asymmetric entropy values must still bind from startup mocks.
	for _, tc := range []struct {
		name, rec, live, wantR, wantF string
	}{
		{"container_ip", "172.18.0.3", "172.18.0.4", "3", "4"},
		{"pod_ip", "10.244.1.7", "10.244.1.9", "7", "9"},
		{"callback_url", "http://172.18.0.3:8080/cb", "http://172.18.0.4:8080/cb", "3", "4"},
		{"worker_name", "worker-3", "worker-7", "3", "7"},
		{"kafka_host", "kafka-0", "kafka-1", "0", "1"},
		{"tenant_lock", "tenant:5:lock-a1b2c3d4", "tenant:7:lock-a1b2c3d4", "5", "7"},
		{"two_digit_id", "10", "11", "10", "11"},
		{"asymmetric_entropy_rec_short", "1", "1000", "1", "1000"},
		{"asymmetric_entropy_live_short", "1000", "1", "1000", "1"},
	} {
		t.Run("binds_"+tc.name, func(t *testing.T) {
			ds := Decide(makeStartup(tc.rec, tc.live))
			d := oWord(t, ds, tc.wantR, tc.wantF)
			if d.Outcome != OutcomeValue || d.From.Mock != "mock-boot" {
				t.Fatalf("%s (%s->%s): got %s, want OutcomeValue from mock-boot", tc.name, tc.rec, tc.live, oDescribe(ds))
			}
		})
	}

	// Client-given ("gave"/"given") 1->0 must still bind when a startup mock
	// also exists in the same input.
	t.Run("given_1_to_0_binds_even_with_startup_scope", func(t *testing.T) {
		earlier := oServed("mock-boot", true, true, Response, oText("body.v", "1"), "0", time.Millisecond)
		earlier = append(earlier, Earlier{
			Mock: "test-req", At: oAt.Add(-time.Second), Own: true, Given: true, Gave: true,
			Seen: []Seen{{Side: Request, Leaf: oText("body.flag", "1"), Live: "0"}},
		})
		in := oInput("body.v", "1", "0", earlier, nil)
		ds := Decide(in)
		d := oWord(t, ds, "1", "0")
		if d.Outcome != OutcomeValue || d.From.Mock != "test-req" {
			t.Fatalf("client-given 1->0 must bind to test-req even with startup scope, got %s", oDescribe(ds))
		}
	})
}

func TestOrderServedViewMock(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	rec := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond),
		`{ SectionSingle msg: {"find":"items","$db":"app"} }`,
		`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"a"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`)
	live1 := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond),
		`{ SectionSingle msg: {"find":"items","$db":"app"} }`,
		`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"b"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`)
	live2 := mongoSectionMock("mock-find", t0, t0.Add(time.Millisecond),
		`{ SectionSingle msg: {"find":"items","$db":"app"} }`,
		`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"c"}],"id":{"$numberLong":"0"}},"ok":{"$numberDouble":"1.0"}} }`)

	// Zero Order has no tracker -> known=false.
	if v, known, ok := (Order{}).ServedViewMock(rec); v != nil || known || ok {
		t.Fatalf("zero Order: got (%v,%v,%v), want (nil,false,false)", v, known, ok)
	}

	// Unstated serve fails closed -> (nil, true, false).
	trUnstated := NewTracker()
	trUnstated.ServedMock(rec)
	if v, known, ok := trUnstated.Placed().Order.ServedViewMock(rec); v != nil || !known || ok {
		t.Fatalf("unstated: got (%v,%v,%v), want (nil,true,false)", v, known, ok)
	}

	// As-recorded serve returns (rec, true, true).
	tr := NewTracker()
	tr.ServedMock(rec)
	tr.ServedMockAsRecorded(rec)
	v, known, ok := tr.Placed().Order.ServedViewMock(rec)
	if !known || !ok || v != rec {
		t.Fatalf("as-recorded: got (%v,%v,%v), want (rec,true,true)", v, known, ok)
	}

	// Mixed as-recorded + live view fails closed -> (nil, true, false).
	tr.ServedMock(rec)
	tr.ServedMockLive(rec, "v1", func() (*models.Mock, error) { return live1, nil })
	if v, known, ok := tr.Placed().Order.ServedViewMock(rec); v != nil || !known || ok {
		t.Fatalf("mixed as-recorded+live: got (%v,%v,%v), want (nil,true,false)", v, known, ok)
	}

	// Single live view returns (live1, true, true).
	tr2 := NewTracker()
	tr2.ServedMock(rec)
	tr2.ServedMockLive(rec, "v1", func() (*models.Mock, error) { return live1, nil })
	v, known, ok = tr2.Placed().Order.ServedViewMock(rec)
	if !known || !ok || v != live1 {
		t.Fatalf("single live view: got (%v,%v,%v), want (live1,true,true)", v, known, ok)
	}

	// Two distinct views fail closed -> (nil, true, false).
	tr2.ServedMock(rec)
	tr2.ServedMockLive(rec, "v2", func() (*models.Mock, error) { return live2, nil })
	if v, known, ok := tr2.Placed().Order.ServedViewMock(rec); v != nil || !known || ok {
		t.Fatalf("multiple views: got (%v,%v,%v), want (nil,true,false)", v, known, ok)
	}

	// Unread view fails closed -> (nil, true, false).
	tr3 := NewTracker()
	tr3.ServedMock(rec)
	tr3.ServedMockLive(rec, "", nil)
	if v, known, ok := tr3.Placed().Order.ServedViewMock(rec); v != nil || !known || ok {
		t.Fatalf("unread view: got (%v,%v,%v), want (nil,true,false)", v, known, ok)
	}

	// Error-returning loader fails closed -> (nil, true, false).
	tr4 := NewTracker()
	tr4.ServedMock(rec)
	tr4.ServedMockLive(rec, "err", func() (*models.Mock, error) { return nil, errors.New("load failed") })
	if v, known, ok := tr4.Placed().Order.ServedViewMock(rec); v != nil || !known || ok {
		t.Fatalf("error loader: got (%v,%v,%v), want (nil,true,false)", v, known, ok)
	}
}
