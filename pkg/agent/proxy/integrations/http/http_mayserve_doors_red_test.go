package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type mayServeDoorDB struct {
	*custHostTestDb
	fakes          *mocknoise.DeliveredFakes
	exact          bool
	openTest       bool
	firstTestFired bool
	now            time.Time
	startupCutoff  time.Time
	sessionPool    []*models.Mock
	sched          *models.WindowSchedule
}

func (d *mayServeDoorDB) ExactServing() bool       { return d.exact }
func (d *mayServeDoorDB) IsTestWindowActive() bool { return d.openTest }
func (d *mayServeDoorDB) IsOutsideTest() bool      { return !d.openTest }
func (d *mayServeDoorDB) HasFirstTestFired() bool  { return d.firstTestFired }
func (d *mayServeDoorDB) StartupCutoff() time.Time { return d.startupCutoff }
func (d *mayServeDoorDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: d.openTest, FirstTestFired: d.firstTestFired}
}
func (d *mayServeDoorDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return d.fakes
}
func (d *mayServeDoorDB) AppClockNow(fallback time.Time) (time.Time, bool) {
	if d.now.IsZero() {
		return fallback, false
	}
	return d.now, true
}
func (d *mayServeDoorDB) RecordedWindowSchedule() *models.WindowSchedule {
	return d.sched
}
func (d *mayServeDoorDB) GetFilteredMocks() ([]*models.Mock, error) {
	if !d.openTest {
		return nil, nil
	}
	return d.custHostTestDb.GetFilteredMocks()
}
func (d *mayServeDoorDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	if !d.openTest {
		return nil, nil
	}
	return d.custHostTestDb.GetFilteredMocks()
}
func (d *mayServeDoorDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	if len(d.sessionPool) == 0 {
		return nil, nil
	}
	out := make([]*models.Mock, 0, len(d.sessionPool))
	for _, m := range d.sessionPool {
		if !d.used[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}
func (d *mayServeDoorDB) GetSessionMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}
func (d *mayServeDoorDB) GetSessionScopedMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}
func (d *mayServeDoorDB) GetStartupMocks() ([]*models.Mock, error) {
	if !d.firstTestFired {
		return d.GetUnFilteredMocks()
	}
	return nil, nil
}
func (d *mayServeDoorDB) UpdateUnFilteredMock(oldMock, _ *models.Mock) bool {
	if oldMock == nil || d.used[oldMock.Name] {
		return false
	}
	d.used[oldMock.Name] = true
	return true
}
func (d *mayServeDoorDB) DeleteUnFilteredMock(m models.Mock) bool {
	if d.used[m.Name] {
		return false
	}
	d.used[m.Name] = true
	return true
}
func (d *mayServeDoorDB) OwnedRecordings() (uint64, []*models.Mock, bool) {
	if !d.openTest {
		return d.setGen, nil, false
	}
	return d.custHostTestDb.OwnedRecordings()
}
func (d *mayServeDoorDB) GetAllTestMocks() ([]*models.Mock, error) {
	if d.openTest {
		return append([]*models.Mock(nil), d.mocks...), nil
	}
	return append([]*models.Mock(nil), d.sessionPool...), nil
}

type httpMayServeCustForm struct {
	name  string
	custA string
	custB string
	custC string
}

type httpMayServeMaskMode struct {
	name         string
	recEmail     string
	liveEmail    string
	piiMask      bool
	learnedSib   bool
	learnedCust  bool
	deliverFakes bool
}

type httpMayServeLayout string

const (
	httpLayoutSingle      httpMayServeLayout = "single"
	httpLayoutListObjects httpMayServeLayout = "list_objects"
	httpLayoutListStrings httpMayServeLayout = "list_strings"
)

func httpMayServeSlotUUID(slot int) string {
	return fmt.Sprintf("90000000-0000-4000-8000-%012d", 9000+slot)
}

func httpMayServeCustomerForms() []httpMayServeCustForm {
	return []httpMayServeCustForm{
		{
			name:  "int5",
			custA: "24567",
			custB: "99999",
			custC: "66666",
		},
		{
			name:  "num5",
			custA: "cust-24567",
			custB: "cust-99999",
			custC: "cust-66666",
		},
		{
			name:  "date_num",
			custA: "cust-20261229-00017",
			custB: "cust-20261229-00018",
			custC: "cust-20261230-00019",
		},
		{
			name:  "prefix_uuid",
			custA: "cust-550e8400-e29b-41d4-a716-446655440001",
			custB: "cust-550e8400-e29b-41d4-a716-446655440002",
			custC: "cust-661f9511-f3ac-42e5-b827-557766551199",
		},
	}
}

func httpMayServeMaskModes() []httpMayServeMaskMode {
	return []httpMayServeMaskMode{
		{
			name:      "unmasked",
			recEmail:  "alice@example.invalid",
			liveEmail: "alice@example.invalid",
		},
		{
			name:         "pii_masked_sibling",
			recEmail:     "masked-rec@example.invalid",
			liveEmail:    "live-user@example.invalid",
			piiMask:      true,
			deliverFakes: true,
		},
		{
			name:       "learned_mark_sibling",
			recEmail:   "rec-sib@example.invalid",
			liveEmail:  "live-sib@example.invalid",
			learnedSib: true,
		},
		{
			name:        "learned_mark_customer_and_sibling",
			recEmail:    "rec-sib@example.invalid",
			liveEmail:   "live-sib@example.invalid",
			learnedSib:  true,
			learnedCust: true,
		},
	}
}

func buildHTTPMayServeBody(layout httpMayServeLayout, cust, email, reqID, extraFields string) string {
	parts := []string{`"op":"notify"`, `"channel":"sms"`, `"req_id":"` + reqID + `"`}
	switch layout {
	case httpLayoutListObjects:
		parts = append(parts, `"customers":[{"id":"`+cust+`","role":"buyer"}]`)
	case httpLayoutListStrings:
		parts = append(parts, `"tags":["tier-gold","`+cust+`"]`)
	default:
		parts = append(parts, `"customer":"`+cust+`"`)
	}
	parts = append(parts, `"email":"`+email+`"`)
	if extraFields != "" {
		parts = append(parts, extraFields)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func httpMayServeLearnedNoise(layout httpMayServeLayout, mode httpMayServeMaskMode) map[string][]string {
	if !mode.learnedSib && !mode.learnedCust {
		return nil
	}
	out := map[string][]string{}
	if mode.learnedSib {
		out["body.email"] = nil
	}
	if mode.learnedCust {
		switch layout {
		case httpLayoutListObjects:
			out["body.customers"] = nil
			out["body.customers.id"] = nil
		case httpLayoutListStrings:
			out["body.tags"] = nil
		default:
			out["body.customer"] = nil
		}
	}
	return out
}

func makeHTTPMayServeMock(
	name string,
	seq int,
	method string,
	rawURL string,
	contentType string,
	body string,
	respBody string,
	ts time.Time,
	perTest bool,
	mode httpMayServeMaskMode,
	reqBodyNoise map[string][]string,
) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": method,
				"destAddr":  "127.0.0.1:8097",
			},
			ReqBodyNoise:     reqBodyNoise,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header: map[string]string{
					"Host": "127.0.0.1:8097",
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
			ID:              seq,
			IsFiltered:      perTest,
			LifetimeDerived: true,
		},
	}
	if contentType != "" {
		m.Spec.HTTPReq.Header["Content-Type"] = contentType
	}
	if perTest {
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		m.TestModeInfo.Lifetime = models.LifetimePerTest
	} else {
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	}
	if mode.piiMask {
		m.Spec.Metadata[piiMetadataKey] = "v1:test"
		m.Spec.Metadata[piiFieldsMetadataKey] = "email: request.body.email"
		m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(mode.recEmail)+"$")
	}
	return m
}

func makeEarlierTestCopies(mA, mB *models.Mock, earlierTS time.Time) []*models.Mock {
	cpA := mA.DeepCopy()
	cpA.Name = "prev-" + mA.Name
	cpA.Spec.ReqTimestampMock = earlierTS
	cpA.Spec.ResTimestampMock = earlierTS.Add(time.Millisecond)
	cpA.TestModeInfo.IsFiltered = true
	cpA.TestModeInfo.Lifetime = models.LifetimePerTest
	cpA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
	if cpA.Spec.HTTPReq != nil {
		cpA.Spec.HTTPReq.Body = strings.ReplaceAll(cpA.Spec.HTTPReq.Body, httpMayServeSlotUUID(1), httpMayServeSlotUUID(101))
		cpA.Spec.HTTPReq.URL = strings.ReplaceAll(cpA.Spec.HTTPReq.URL, httpMayServeSlotUUID(1), httpMayServeSlotUUID(101))
	}

	cpB := mB.DeepCopy()
	cpB.Name = "prev-" + mB.Name
	cpB.Spec.ReqTimestampMock = earlierTS.Add(2 * time.Millisecond)
	cpB.Spec.ResTimestampMock = earlierTS.Add(3 * time.Millisecond)
	cpB.TestModeInfo.IsFiltered = true
	cpB.TestModeInfo.Lifetime = models.LifetimePerTest
	cpB.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
	if cpB.Spec.HTTPReq != nil {
		cpB.Spec.HTTPReq.Body = strings.ReplaceAll(cpB.Spec.HTTPReq.Body, httpMayServeSlotUUID(3), httpMayServeSlotUUID(103))
		cpB.Spec.HTTPReq.URL = strings.ReplaceAll(cpB.Spec.HTTPReq.URL, httpMayServeSlotUUID(3), httpMayServeSlotUUID(103))
	}

	return []*models.Mock{cpA, cpB}
}

func buildMayServeDoorDB(
	exact bool,
	openTest bool,
	firstTestFired bool,
	liveNow time.Time,
	mode httpMayServeMaskMode,
	activeMocks []*models.Mock,
	earlierMocks []*models.Mock,
	windows []models.TestWindow,
) *mayServeDoorDB {
	var base *custHostTestDb
	if openTest {
		base = newCustHostTestDb(activeMocks, earlierMocks)
	} else {
		all := make([]*models.Mock, 0, len(activeMocks)+len(earlierMocks))
		all = append(all, activeMocks...)
		all = append(all, earlierMocks...)
		base = newCustHostTestDb(nil, all)
	}
	var fakes *mocknoise.DeliveredFakes
	if mode.deliverFakes && mode.liveEmail != "" {
		fakes = newCustNumDeliveredFakes(mode.liveEmail)
	}
	var sched *models.WindowSchedule
	if len(windows) > 0 {
		sched = models.NewWindowSchedule(windows)
	}
	db := &mayServeDoorDB{
		custHostTestDb: base,
		fakes:          fakes,
		exact:          exact,
		openTest:       openTest,
		firstTestFired: firstTestFired,
		now:            liveNow,
		sched:          sched,
	}
	if !openTest {
		db.sessionPool = append([]*models.Mock(nil), activeMocks...)
	}
	return db
}

// TestHTTP_MayServeDoors_RedBefore runs a table test across every HTTP/1.1 door
// that can serve a recording past Rule 5 plus the before-first-test control:
//  1. door1_eval_value_pair_app_minted (strict_dynamicval.go:5580)
//  2. door2_match_non_strict_fuzzy (match.go:4629,:4657,:4682,:6055,:6072,:6207,:6278,:6392)
//  3. door3_strict_noise_detect (strict_noise_detect.go:750)
//  4. door4_strict_array_order (strict_array_order.go:821)
//  5. door5_strict_clock_distance (strict_clock_distance.go:1878)
//  6. door6_strict_masked_path (strict_masked_path.go:1221)
//  7. door7_strict_fast_index (strict_fast_index.go:2146,:2245)
//  8. door8_decode_outside_rule_a_pause (decode.go:793,:979)
//  9. door9_decode_dynamic_repeat_read (decode.go:873,:1164)
//  10. door10_before_first_test_control (startup call before first test must not refuse)
//
// Each door uses distinct req_id UUIDs per recorded slot (1..3) and live slot
// (10..13) so Step 2 never collapses A1 == A2 and every live call enters the
// non-exact path. Live sends C first (must be refused and consume nothing),
// then A1, A2, B1 in order (must return a1, a2, b1).
func TestHTTP_MayServeDoors_RedBefore(t *testing.T) {
	recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	startupTS := recBase.Add(2 * time.Second)
	earlierTS := recBase.Add(11 * time.Second)
	pauseTS := recBase.Add(25 * time.Second)
	openTS := recBase.Add(41 * time.Second)
	liveNextDay := recBase.Add(24 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(45 * time.Second)},
	}

	type doorCase struct {
		name            string
		layouts         []httpMayServeLayout
		modes           []httpMayServeMaskMode
		beforeFirstCtrl bool
		buildEnv        func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB)
		invoke          func(t *testing.T, h *HTTP, db *mayServeDoorDB, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool)
		wantOrder       [3]string
	}

	callMatch := func(
		t *testing.T,
		h *HTTP,
		db *mayServeDoorDB,
		method string,
		rawURL string,
		contentType string,
		body string,
		detect bool,
		strict bool,
		correlate bool,
		allowRuleA bool,
		allowRepeatRead bool,
	) (*models.Mock, bool) {
		t.Helper()
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", rawURL, err)
		}
		hdr := nethttp.Header{"Host": {"127.0.0.1:8097"}}
		if contentType != "" {
			hdr.Set("Content-Type", contentType)
		}
		in := &req{
			method: method,
			url:    u,
			header: hdr,
			body:   bytes.Clone([]byte(body)),
		}
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
		ctx = context.WithValue(ctx, storeKey{}, db)
		var how servedAs
		ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, detect, strict, true, correlate)
		if matchErr != nil {
			t.Fatalf("matchServing(%s %s): %v", method, rawURL, matchErr)
		}
		if !ok && allowRuleA {
			strictN := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
			if picked := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, strictN, nil, nil, nil, true); picked != nil {
				_ = db.MarkMockAsUsed(*picked)
				return picked, true
			}
		}
		if !ok && allowRepeatRead {
			repeatN := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
			if dynStub := h.strictDynamicRepeatRead(ctx, in, db, repeatN); dynStub != nil {
				return dynStub, true
			}
		}
		return served, ok
	}

	allLayouts := []httpMayServeLayout{httpLayoutSingle, httpLayoutListObjects, httpLayoutListStrings}
	allModes := httpMayServeMaskModes()
	twoModes := []httpMayServeMaskMode{allModes[0], allModes[1]}
	pathModes := []httpMayServeMaskMode{allModes[1], allModes[3]}

	doors := []doorCase{
		{
			name:      "door1_eval_value_pair_app_minted",
			layouts:   allLayouts,
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), "")
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), "")
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), "")
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, openTS, true, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, learned)
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), "")
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, false, false, true, false, false)
			},
		},
		{
			name:      "door2_match_non_strict_fuzzy",
			layouts:   allLayouts,
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), "")
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), "")
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), "")
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, openTS, true, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, learned)
				db := buildMayServeDoorDB(false, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), "")
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, true, false, true, false, false)
			},
		},
		{
			name:      "door3_strict_noise_detect",
			layouts:   allLayouts,
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), "")
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), "")
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), "")
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, openTS, true, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, learned)
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), "")
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, true, false, true, false, false)
			},
		},
		{
			name:      "door4_strict_array_order",
			layouts:   []httpMayServeLayout{httpLayoutSingle, httpLayoutListStrings},
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				recOrder := `"order_tags":["alpha","beta"]`
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), recOrder)
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), recOrder)
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), recOrder)
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, openTS, true, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, learned)
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				liveOrder := `"order_tags":["beta","alpha"]`
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), liveOrder)
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, false, false, true, false, false)
			},
		},
		{
			name:      "door5_strict_clock_distance",
			layouts:   allLayouts,
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				recTS := `"ts":"2026-12-29T10:00:00Z"`
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), recTS)
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), recTS)
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), recTS)
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, openTS, true, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, learned)
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				liveTS := `"ts":"2026-12-30T10:00:00Z"`
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), liveTS)
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, false, false, true, false, false)
			},
		},
		{
			name:      "door6_strict_masked_path",
			layouts:   []httpMayServeLayout{httpLayoutSingle},
			modes:     pathModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				mk := func(name string, seq int, cust string, ts time.Time) *models.Mock {
					body := `{"op":"notify","req_id":"` + httpMayServeSlotUUID(seq) + `","email":"` + mode.recEmail + `"}`
					var learned map[string][]string
					if mode.learnedSib {
						learned = map[string][]string{"body.email": nil}
					}
					m := makeHTTPMayServeMock(name, seq, nethttp.MethodPost, "http://127.0.0.1:8097/customers/"+cust+"/orders", "application/json", body, `{"ok":true}`, ts, true, mode, learned)
					if !mode.piiMask {
						m.Spec.Metadata[piiMetadataKey] = "v1:test"
						m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(mode.recEmail)+"$")
					}
					if mode.learnedCust {
						if m.Spec.ReqBodyNoise == nil {
							m.Spec.ReqBodyNoise = map[string][]string{}
						}
						m.Spec.ReqBodyNoise["path.1"] = nil
					}
					return m
				}
				mA1 := mk("a1", 1, form.custA, openTS)
				mA2 := mk("a2", 2, form.custA, openTS.Add(2*time.Millisecond))
				mB1 := mk("b1", 3, form.custB, openTS.Add(4*time.Millisecond))
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				body := `{"op":"notify","req_id":"` + httpMayServeSlotUUID(slot) + `","email":"` + mode.liveEmail + `"}`
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/customers/"+cust+"/orders", "application/json", body, false, false, true, false, false)
			},
		},
		{
			name:      "door7_strict_fast_index",
			layouts:   []httpMayServeLayout{httpLayoutSingle},
			modes:     twoModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				mkBody := func(cust string) string {
					return "customer=" + cust + "&email=" + mode.recEmail + "&ts=2026-12-29"
				}
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/octet-stream", mkBody(form.custA), `{"ok":true}`, openTS, true, mode, nil)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/octet-stream", mkBody(form.custA), `{"ok":true}`, openTS.Add(2*time.Millisecond), true, mode, nil)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/octet-stream", mkBody(form.custB), `{"ok":true}`, openTS.Add(4*time.Millisecond), true, mode, nil)
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode, cust string, _ int) (*models.Mock, bool) {
				ts := "2026-12-29"
				if mode.piiMask {
					ts = "2026-12-30"
				}
				body := "customer=" + cust + "&email=" + mode.liveEmail + "&ts=" + ts
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/octet-stream", body, false, false, true, false, false)
			},
		},
		{
			name:      "door8_decode_outside_rule_a_pause",
			layouts:   allLayouts,
			modes:     allModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				recTS := `"ts":"2026-12-29T10:00:00Z"`
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), recTS)
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), recTS)
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), recTS)
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, pauseTS, false, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, pauseTS.Add(2*time.Millisecond), false, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, pauseTS.Add(4*time.Millisecond), false, mode, learned)
				db := buildMayServeDoorDB(true, false, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				liveTS := `"ts":"2026-12-30T10:00:00Z"`
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), liveTS)
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, false, false, true, true, false)
			},
		},
		{
			name:      "door9_decode_dynamic_repeat_read",
			layouts:   []httpMayServeLayout{httpLayoutSingle},
			modes:     twoModes,
			wantOrder: [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				mkURL := func(cust string, seq int) string {
					base := "http://127.0.0.1:8097/customers/" + cust + "/profile?req_id=" + httpMayServeSlotUUID(seq) + "&ts=2026-12-29"
					if mode.piiMask {
						return base + "&email=" + url.QueryEscape(mode.recEmail)
					}
					return base
				}
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodGet, mkURL(form.custA, 1), "", "", `{"receipt":9101}`, openTS, true, mode, nil)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodGet, mkURL(form.custA, 2), "", "", `{"receipt":9102}`, openTS.Add(2*time.Millisecond), true, mode, nil)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodGet, mkURL(form.custB, 3), "", "", `{"receipt":9103}`, openTS.Add(4*time.Millisecond), true, mode, nil)
				if mode.piiMask {
					mA1.Spec.Metadata[piiFieldsMetadataKey] = "email: request.query.email"
					mA2.Spec.Metadata[piiFieldsMetadataKey] = "email: request.query.email"
					mB1.Spec.Metadata[piiFieldsMetadataKey] = "email: request.query.email"
				}
				db := buildMayServeDoorDB(true, true, true, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, _ httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				rawURL := "http://127.0.0.1:8097/customers/" + cust + "/profile?req_id=" + httpMayServeSlotUUID(slot) + "&ts=2026-12-30"
				if mode.piiMask {
					rawURL += "&email=" + url.QueryEscape(mode.liveEmail)
				}
				return callMatch(t, h, db, nethttp.MethodGet, rawURL, "", "", false, false, true, false, true)
			},
		},
		{
			name:            "door10_before_first_test_control",
			layouts:         []httpMayServeLayout{httpLayoutSingle},
			modes:           []httpMayServeMaskMode{allModes[3]},
			beforeFirstCtrl: true,
			wantOrder:       [3]string{"a1", "a2", "b1"},
			buildEnv: func(t *testing.T, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) (*HTTP, *mayServeDoorDB) {
				learned := httpMayServeLearnedNoise(layout, mode)
				bA1 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(1), "")
				bA2 := buildHTTPMayServeBody(layout, form.custA, mode.recEmail, httpMayServeSlotUUID(2), "")
				bB1 := buildHTTPMayServeBody(layout, form.custB, mode.recEmail, httpMayServeSlotUUID(3), "")
				mA1 := makeHTTPMayServeMock("a1", 1, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA1, `{"ok":true}`, startupTS, false, mode, learned)
				mA2 := makeHTTPMayServeMock("a2", 2, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bA2, `{"ok":true}`, startupTS.Add(2*time.Millisecond), false, mode, learned)
				mB1 := makeHTTPMayServeMock("b1", 3, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", bB1, `{"ok":true}`, startupTS.Add(4*time.Millisecond), false, mode, learned)
				mA1.TestModeInfo.IsStartup = true
				mA2.TestModeInfo.IsStartup = true
				mB1.TestModeInfo.IsStartup = true
				db := buildMayServeDoorDB(true, false, false, liveNextDay, mode, []*models.Mock{mA1, mA2, mB1}, makeEarlierTestCopies(mA1, mB1, earlierTS), windows)
				db.startupCutoff = recBase.Add(5 * time.Second)
				return &HTTP{Logger: zap.NewNop()}, db
			},
			invoke: func(t *testing.T, h *HTTP, db *mayServeDoorDB, _ httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode, cust string, slot int) (*models.Mock, bool) {
				body := buildHTTPMayServeBody(layout, cust, mode.liveEmail, httpMayServeSlotUUID(slot), "")
				return callMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/sms", "application/json", body, true, false, true, true, false)
			},
		},
	}

	assertOwnOrder := func(t *testing.T, door doorCase, h *HTTP, db *mayServeDoorDB, form httpMayServeCustForm, layout httpMayServeLayout, mode httpMayServeMaskMode) {
		t.Helper()
		calls := []struct {
			label string
			cust  string
			slot  int
			want  string
		}{
			{label: "A1", cust: form.custA, slot: 11, want: door.wantOrder[0]},
			{label: "A2", cust: form.custA, slot: 12, want: door.wantOrder[1]},
			{label: "B1", cust: form.custB, slot: 13, want: door.wantOrder[2]},
		}
		for _, c := range calls {
			beforeCall := httpFinalMayServeCallCount()
			got, ok := door.invoke(t, h, db, form, layout, mode, c.cust, c.slot)
			if !ok || got == nil || got.Name != c.want {
				gotName := "<nil>"
				if got != nil {
					gotName = got.Name
				}
				t.Errorf("%s/%s/%s/%s %s (%s): got (ok=%v, mock=%s), want (true, %s)",
					door.name, form.name, layout, mode.name, c.label, c.cust, ok, gotName, c.want)
			} else if httpFinalMayServeCallCount() <= beforeCall {
				t.Errorf("%s/%s/%s/%s %s (%s): served %s without passing through final MayServe gate",
					door.name, form.name, layout, mode.name, c.label, c.cust, got.Name)
			}
		}
	}

	for _, door := range doors {
		door := door
		t.Run(door.name, func(t *testing.T) {
			for _, form := range httpMayServeCustomerForms() {
				form := form
				for _, layout := range door.layouts {
					layout := layout
					for _, mode := range door.modes {
						mode := mode
						t.Run(form.name+"/"+string(layout)+"/"+mode.name, func(t *testing.T) {
							h, db := door.buildEnv(t, form, layout, mode)
							gateBefore := httpFinalMayServeCallCount()

							if door.beforeFirstCtrl {
								gotC, okC := door.invoke(t, h, db, form, layout, mode, form.custC, 10)
								if !okC || gotC == nil || gotC.Name != "a1" {
									gotName := "<nil>"
									if gotC != nil {
										gotName = gotC.Name
									}
									t.Errorf("%s/%s/%s/%s before-first-test C (%s): got (ok=%v, mock=%s), want (true, a1)",
										door.name, form.name, layout, mode.name, form.custC, okC, gotName)
								}
								if calls := httpFinalMayServeCallCount() - gateBefore; calls < 1 {
									t.Errorf("%s/%s/%s/%s before-first-test bypassed final MayServe gate (calls=%d, want >=1)",
										door.name, form.name, layout, mode.name, calls)
								}
								return
							}

							// 1. Stranger C asks first: must be refused and consume nothing.
							gotC, okC := door.invoke(t, h, db, form, layout, mode, form.custC, 10)
							if okC || gotC != nil {
								gotName := "<nil>"
								if gotC != nil {
									gotName = gotC.Name
								}
								t.Errorf("RED-BEFORE [%s/%s/%s/%s]: stranger C (%s) wrongly served mock=%s (want refused)",
									door.name, form.name, layout, mode.name, form.custC, gotName)
								// Verify on a fresh DB that own calls A1, A2, B1 are still answered in order.
								hFresh, dbFresh := door.buildEnv(t, form, layout, mode)
								assertOwnOrder(t, door, hFresh, dbFresh, form, layout, mode)
								return
							}
							if len(db.used) != 0 {
								t.Fatalf("%s/%s/%s/%s: refused stranger C consumed recordings: %v",
									door.name, form.name, layout, mode.name, db.used)
							}

							// 2. Own recorded calls A1, A2, B1 must still be answered in order,
							// and every served call must have passed through the final MayServe gate.
							assertOwnOrder(t, door, h, db, form, layout, mode)
							if calls := httpFinalMayServeCallCount() - gateBefore; calls < 3 {
								t.Errorf("%s/%s/%s/%s bypassed final MayServe gate (calls=%d, want >=3)",
									door.name, form.name, layout, mode.name, calls)
							}
						})
					}
				}
			}
		})
	}
}

// TestHTTP_MayServe_TwoPodHeartbeat_BareReceiptWrite verifies that HTTP/1.1
// passes BareReceiptWrite=isHTTPDataFreeWrite(input, cand) to MayServe and
// LearnedMarkRule5Lookup: a two-pod heartbeat bare-receipt write with a fresh
// bare UUID and a learned mark during an open test is confirmed, while a
// data-bearing write on the same shape stays refused.
func TestHTTP_MayServe_TwoPodHeartbeat_BareReceiptWrite(t *testing.T) {
	recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	earlierTS := recBase.Add(11 * time.Second)
	pauseTS := recBase.Add(25 * time.Second)
	openTS := recBase.Add(41 * time.Second)
	liveNextDay := recBase.Add(24 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(45 * time.Second)},
	}
	podA := "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	podB := "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	livePod := "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
	learned := map[string][]string{"body.pod": nil}

	runCase := func(t *testing.T, openTest bool, respBody string, wantServed bool) {
		t.Helper()
		mk := func(name string, seq int, pod string, ts time.Time) *models.Mock {
			body := fmt.Sprintf(`{"op":"heartbeat","pod":"%s","req_id":"d4e5f6a7-b8c9-4d0e-8f1a-%012x"}`, pod, 0x10a2b3c4d500+seq)
			m := makeHTTPMayServeMock(name, seq, nethttp.MethodPost, "http://127.0.0.1:8097/hb", "application/json", body, respBody, ts, false, httpMayServeMaskMode{}, learned)
			return m
		}
		all := make([]*models.Mock, 0, 12)
		for i := 0; i < 4; i++ {
			pod := podA
			if i%2 == 1 {
				pod = podB
			}
			all = append(all, mk(fmt.Sprintf("prev-%d", i), i+1, pod, earlierTS.Add(time.Duration(i)*time.Millisecond)))
		}
		pauseMocks := make([]*models.Mock, 0, 4)
		for i := 0; i < 4; i++ {
			pod := podA
			if i%2 == 1 {
				pod = podB
			}
			m := mk(fmt.Sprintf("pause-%d", i), i+10, pod, pauseTS.Add(time.Duration(i)*time.Millisecond))
			pauseMocks = append(pauseMocks, m)
			all = append(all, m)
		}
		openMocks := make([]*models.Mock, 0, 4)
		for i := 0; i < 4; i++ {
			pod := podA
			if i%2 == 1 {
				pod = podB
			}
			m := mk(fmt.Sprintf("open-%d", i), i+20, pod, openTS.Add(time.Duration(i)*time.Millisecond))
			openMocks = append(openMocks, m)
			all = append(all, m)
		}

		var db *mayServeDoorDB
		if openTest {
			db = buildMayServeDoorDB(true, true, true, liveNextDay, httpMayServeMaskMode{}, openMocks, all[:8], windows)
			db.sessionPool = pauseMocks
		} else {
			db = buildMayServeDoorDB(true, false, true, liveNextDay, httpMayServeMaskMode{}, pauseMocks, append(all[:4], openMocks...), windows)
		}
		u, err := url.Parse("http://127.0.0.1:8097/hb")
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"op":"heartbeat","pod":"` + livePod + `","req_id":"e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"}`),
		}
		ctx := withHTTPMayServeState(context.Background(), db, in, nil, nil, nil)
		got := httpFinalMayServe(ctx, db, in, pauseMocks[0], all)
		if got != wantServed {
			t.Fatalf("openTest=%v resp=%s: httpFinalMayServe=%v, want %v", openTest, respBody, got, wantServed)
		}
	}

	t.Run("pause_bare_receipt_write_confirmed", func(t *testing.T) {
		runCase(t, false, `{"ok":true}`, true)
	})
	t.Run("open_test_pause_heartbeat_bare_receipt_confirmed", func(t *testing.T) {
		runCase(t, true, `{"ok":true}`, true)
	})
	t.Run("pause_data_bearing_write_refused", func(t *testing.T) {
		runCase(t, false, `{"account_id":"acct-77","balance":9900}`, false)
	})
}
