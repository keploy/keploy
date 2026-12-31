package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

const learnWordAutoLearnedMetaKey = "keployAutoLearnedNoise"

// learnWordTestDB wraps mayServeDoorDB to capture persisted ReqBodyNoise and
// Metadata stamps on every consume/update call, and exposes InboundOrigin,
// BeforeFirstTest, and RunPlacer for open-test, pause, and startup tests.
type learnWordTestDB struct {
	*mayServeDoorDB
	mu          sync.Mutex
	inbound     *dynamicval.KnownSet
	beforeFirst bool
	reached     int
	origNoise   map[string]map[string][]string
	savedNoise  map[string]map[string][]string
	savedMeta   map[string]map[string]string
}

func newLearnWordTestDB(
	openTest bool,
	firstTestFired bool,
	reached int,
	liveNow time.Time,
	activeMocks []*models.Mock,
	earlierMocks []*models.Mock,
	windows []models.TestWindow,
	inbound *dynamicval.KnownSet,
) *learnWordTestDB {
	base := buildMayServeDoorDB(
		true,
		openTest,
		firstTestFired,
		liveNow,
		httpMayServeMaskMode{},
		activeMocks,
		earlierMocks,
		windows,
	)
	origNoise := make(map[string]map[string][]string, len(activeMocks)+len(earlierMocks))
	for _, list := range [][]*models.Mock{activeMocks, earlierMocks} {
		for _, m := range list {
			if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
				cp := make(map[string][]string, len(m.Spec.ReqBodyNoise))
				for k, v := range m.Spec.ReqBodyNoise {
					vc := make([]string, len(v))
					copy(vc, v)
					cp[k] = vc
				}
				origNoise[m.Name] = cp
			}
		}
	}
	return &learnWordTestDB{
		mayServeDoorDB: base,
		inbound:        inbound,
		beforeFirst:    !openTest && !firstTestFired,
		reached:        reached,
		origNoise:      origNoise,
		savedNoise:     make(map[string]map[string][]string),
		savedMeta:      make(map[string]map[string]string),
	}
}

func (d *learnWordTestDB) recordPersisted(m models.Mock) {
	if len(m.Spec.ReqBodyNoise) > 0 {
		orig := d.origNoise[m.Name]
		diff := make(map[string][]string)
		for k, v := range m.Spec.ReqBodyNoise {
			if _, existed := orig[k]; !existed {
				vc := make([]string, len(v))
				copy(vc, v)
				diff[k] = vc
			}
		}
		if len(diff) > 0 {
			d.savedNoise[m.Name] = diff
		}
	}
	if len(m.Spec.Metadata) > 0 {
		mc := make(map[string]string, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			mc[k] = v
		}
		d.savedMeta[m.Name] = mc
	}
}

func (d *learnWordTestDB) IsRecordingUsed(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m == nil {
		return false
	}
	return d.used[m.Name]
}

func (d *learnWordTestDB) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mayServeDoorDB.DeleteFilteredMock(m) {
		return false
	}
	d.recordPersisted(m)
	return true
}

func (d *learnWordTestDB) DeleteUnFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mayServeDoorDB.DeleteUnFilteredMock(m) {
		return false
	}
	d.recordPersisted(m)
	return true
}

func (d *learnWordTestDB) MarkMockAsUsed(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mayServeDoorDB.MarkMockAsUsed(m) {
		return false
	}
	d.recordPersisted(m)
	return true
}

func (d *learnWordTestDB) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mayServeDoorDB.UpdateUnFilteredMock(oldMock, newMock) {
		return false
	}
	if newMock != nil {
		d.recordPersisted(*newMock)
	}
	return true
}

func (d *learnWordTestDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return d.inbound, false
}

func (d *learnWordTestDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeRecordedSet("", visit)
}

func (d *learnWordTestDB) BeforeFirstTest() bool {
	return d.beforeFirst
}

func (d *learnWordTestDB) RunPlace() models.RunPlace {
	return models.RunPlace{Windows: d.sched, Reached: d.reached}
}

func (d *learnWordTestDB) RunPlaceChanged() <-chan struct{} {
	return nil
}

func (d *learnWordTestDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}

func (d *learnWordTestDB) OpenTestRecordings() []*models.Mock {
	if !d.openTest {
		return nil
	}
	return append([]*models.Mock(nil), d.mocks...)
}

func (d *learnWordTestDB) ClaimHold(string) bool {
	return false
}

var (
	_ integrations.InboundOriginProvider = (*learnWordTestDB)(nil)
	_ integrations.RunPlacer             = (*learnWordTestDB)(nil)
)

func makeLearnWordMock(
	name string,
	seq int,
	body string,
	respBody string,
	ts time.Time,
	perTest bool,
	reqBodyNoise map[string][]string,
	stampedFields string,
) *models.Mock {
	m := makeHTTPMayServeMock(
		name,
		seq,
		nethttp.MethodPost,
		"http://127.0.0.1:8097/orders",
		"application/json",
		body,
		respBody,
		ts,
		perTest,
		httpMayServeMaskMode{},
		reqBodyNoise,
	)
	if stampedFields != "" {
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = make(map[string]string)
		}
		m.Spec.Metadata[learnWordAutoLearnedMetaKey] = stampedFields
	}
	return m
}

func invokeLearnWordMatch(
	t *testing.T,
	h *HTTP,
	db *learnWordTestDB,
	body string,
	detect bool,
	strict bool,
) (*models.Mock, bool, *matchDiag, *models.MockMismatchReport) {
	t.Helper()
	rawURL := "http://127.0.0.1:8097/orders"
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	hdr := nethttp.Header{
		"Host":         {"127.0.0.1:8097"},
		"Content-Type": {"application/json"},
	}
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: hdr,
		body:   bytes.Clone([]byte(body)),
	}
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, diag, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, detect, strict, true, true)
	if matchErr != nil {
		t.Fatalf("matchServing(detect=%v, strict=%v): %v", detect, strict, matchErr)
	}
	var report *models.MockMismatchReport
	if !ok {
		httpReq, reqErr := nethttp.NewRequest(nethttp.MethodPost, rawURL, bytes.NewReader(in.body))
		if reqErr != nil {
			t.Fatalf("NewRequest: %v", reqErr)
		}
		httpReq.Header = hdr.Clone()
		httpReq.Host = "127.0.0.1:8097"
		allMocks, _ := db.GetAllTestMocks()
		report = h.buildHTTPMismatchReport(ctx, httpReq, in.body, db, allMocks, nil, nil, diag)
	}
	return served, ok, diag, report
}

func assertOnlyLearnedFieldAndStamp(t *testing.T, db *learnWordTestDB, mockName, wantField string) {
	t.Helper()
	noise := db.savedNoise[mockName]
	if len(noise) != 1 {
		t.Fatalf("mock %q persisted ReqBodyNoise = %v, want exactly 1 key %q", mockName, noise, wantField)
	}
	if _, ok := noise[wantField]; !ok {
		t.Fatalf("mock %q persisted ReqBodyNoise = %v, missing %q", mockName, noise, wantField)
	}
	meta := db.savedMeta[mockName]
	stamp := strings.TrimSpace(meta[learnWordAutoLearnedMetaKey])
	if stamp == "" {
		t.Fatalf("mock %q missing %q metadata stamp after auto-learn (meta=%v)", mockName, learnWordAutoLearnedMetaKey, meta)
	}
	found := false
	for _, part := range strings.Split(stamp, ",") {
		if strings.TrimSpace(part) == wantField {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("mock %q %q stamp = %q, want field %q", mockName, learnWordAutoLearnedMetaKey, stamp, wantField)
	}
}

func diagOrReportNamesField(diag *matchDiag, report *models.MockMismatchReport, shortName, fullPath string) bool {
	if diag != nil {
		for _, sf := range diag.differs {
			if sf.diff.Path == fullPath || sf.diff.Path == shortName || strings.Contains(sf.diff.Path, shortName) {
				return true
			}
		}
	}
	if report != nil {
		for _, fd := range report.FieldDiffs {
			if fd.Path == fullPath || fd.Path == shortName || strings.Contains(fd.Path, shortName) {
				return true
			}
		}
		if strings.Contains(report.Diff, fullPath) || strings.Contains(report.Diff, shortName) {
			return true
		}
	}
	return false
}

// TestHTTP_LearnWord exercises guarded plain-word noise learning,
// per-field auto-learned metadata stamps on strict replay, legacy unstamped
// mark refusal, strict drift reporting, precedence, forbidden entity/ID/origin
// vetoes, multi-recording order, pause-shift serving, and app-startup lock.
func TestHTTP_LearnWord(t *testing.T) {
	recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	startupTS := recBase.Add(2 * time.Second)
	t1TS := recBase.Add(11 * time.Second)
	pause1TS := recBase.Add(25 * time.Second)
	t2TS := recBase.Add(41 * time.Second)
	pause2TS := recBase.Add(55 * time.Second)
	t3TS := recBase.Add(71 * time.Second)
	liveNow := recBase.Add(24 * time.Hour)

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(45 * time.Second)},
		{TestCase: "test-3", Start: recBase.Add(70 * time.Second), End: recBase.Add(75 * time.Second)},
	}

	t.Run("row1_auto_replay_learns_plain_word_region_only", func(t *testing.T) {
		prevUS := makeLearnWordMock("prev-us", 1, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":"prev-1"}`, t1TS, true, nil, "")
		prevAP := makeLearnWordMock("prev-ap", 2, `{"region":"ap","currency":"USD","status":"pending"}`, `{"slot":"prev-2"}`, t2TS, true, nil, "")
		openEU := makeLearnWordMock("open-eu", 3, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"open-3"}`, t3TS, true, nil, "")

		db := newLearnWordTestDB(true, true, 5, liveNow, []*models.Mock{openEU}, []*models.Mock{prevUS, prevAP}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		// A never-recorded plain word ("ca") learns ONLY body.region onto open-eu.
		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"ca","currency":"USD","status":"pending"}`, true, false)
		if !ok || served == nil || served.Name != "open-eu" {
			t.Fatalf("auto-replay plain word region=ca against open-eu: got (ok=%v, served=%v), want open-eu", ok, served)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "open-eu", "body.region")
	})

	t.Run("statusread_equal_recording_of_another_test_served_first_zero_marks", func(t *testing.T) {
		otherShipped := makeHTTPMayServeMock("other-shipped", 1, nethttp.MethodGet, "http://127.0.0.1:8097/orders?op=list&status=shipped", "application/json", "", `{"rows":"shipped"}`, t1TS, true, httpMayServeMaskMode{}, nil)
		openPaid := makeHTTPMayServeMock("open-paid", 2, nethttp.MethodGet, "http://127.0.0.1:8097/orders?op=list&status=paid", "application/json", "", `{"rows":"paid"}`, t2TS, true, httpMayServeMaskMode{}, nil)

		// Pass 1 (learning ON): open test owns only paid; live asks for shipped
		// (recorded in another test). Step (b) MUST serve other-shipped with 0
		// marks learned, never serving paid rows or marking status.
		dbLearn := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openPaid}, []*models.Mock{otherShipped}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		for call := 1; call <= 2; call++ {
			served, ok := invokeHTTPTestMatch(t, h, dbLearn, nethttp.MethodGet, "http://127.0.0.1:8097/orders?op=list&status=shipped", "", true, false)
			if !ok || served == nil || served.Name != "other-shipped" || served.Spec.HTTPResp.Body != `{"rows":"shipped"}` {
				t.Fatalf("statusread learn call %d (status=shipped): want other-shipped rows, got ok=%v served=%v", call, ok, served)
			}
			if len(dbLearn.savedNoise) != 0 {
				t.Fatalf("statusread learn call %d must learn 0 marks (never status), got %v", call, dbLearn.savedNoise)
			}
		}

		// Pass 2 (CI strict replay, learning OFF): equal recording of another
		// test still answers shipped with 0 marks, while a never-recorded status
		// ("cancelled") is refused with 0 wrong rows.
		dbCI := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openPaid}, []*models.Mock{otherShipped}, windows, nil)
		servedCI, okCI := invokeHTTPTestMatch(t, h, dbCI, nethttp.MethodGet, "http://127.0.0.1:8097/orders?op=list&status=shipped", "", false, true)
		if !okCI || servedCI == nil || servedCI.Name != "other-shipped" || servedCI.Spec.HTTPResp.Body != `{"rows":"shipped"}` {
			t.Fatalf("statusread CI replay (status=shipped): want other-shipped rows, got ok=%v served=%v", okCI, servedCI)
		}
		servedUnrec, okUnrec := invokeHTTPTestMatch(t, h, dbCI, nethttp.MethodGet, "http://127.0.0.1:8097/orders?op=list&status=cancelled", "", false, true)
		if okUnrec || servedUnrec != nil {
			t.Fatalf("statusread CI replay (unrecorded status=cancelled): must refuse, got ok=%v served=%v", okUnrec, servedUnrec)
		}
	})

	t.Run("row2_ci_stamped_single_test_eu_eu_us_with_earlier_eu_passes", func(t *testing.T) {
		mark := map[string][]string{"body.region": {}}
		prevEU := makeLearnWordMock("prev-eu", 1, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"prev"}`, t1TS, true, mark, "body.region")
		open1 := makeLearnWordMock("open-eu-1", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":1}`, t2TS, true, mark, "body.region")
		open2 := makeLearnWordMock("open-eu-2", 3, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":2}`, t2TS.Add(2*time.Millisecond), true, mark, "body.region")
		open3 := makeLearnWordMock("open-us-3", 4, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":3}`, t2TS.Add(4*time.Millisecond), true, mark, "body.region")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2, open3}, []*models.Mock{prevEU}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		// Exact match open-us-3 must serve on live "us", and stamped marks must allow
		// live "ap" and "ca" on the remaining open-eu recordings without repeat-cohort refusal.
		for i, liveRegion := range []string{"us", "ap", "ca"} {
			body := fmt.Sprintf(`{"region":%q,"currency":"USD","status":"pending"}`, liveRegion)
			served, ok, _, _ := invokeLearnWordMatch(t, h, db, body, false, true)
			if !ok || served == nil {
				t.Fatalf("strict CI replay call %d (region=%s) with stamped body.region: got refused, want served", i+1, liveRegion)
			}
			if i == 0 && served.Name != "open-us-3" {
				t.Fatalf("strict CI replay call 1 (region=us): got %q, want exact match open-us-3", served.Name)
			}
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("strict CI replay must learn 0 new marks, got %v", db.savedNoise)
		}
	})

	t.Run("row2_ci_unstamped_legacy_mark_refused_by_cohort_repeat_check", func(t *testing.T) {
		mark := map[string][]string{"body.region": {}}
		prevEU := makeLearnWordMock("prev-eu", 1, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"prev"}`, t1TS, true, mark, "")
		open1 := makeLearnWordMock("open-eu-1", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":1}`, t2TS, true, mark, "")
		open2 := makeLearnWordMock("open-eu-2", 3, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":2}`, t2TS.Add(2*time.Millisecond), true, mark, "")
		open3 := makeLearnWordMock("open-us-3", 4, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":3}`, t2TS.Add(4*time.Millisecond), true, mark, "")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2, open3}, []*models.Mock{prevEU}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"ap","currency":"USD","status":"pending"}`, false, true)
		if ok || served != nil {
			t.Fatalf("unstamped legacy ReqBodyNoise mark on repeating cohort must be refused, got served=%v", served)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused unstamped call must consume nothing, used=%v", db.used)
		}
	})

	t.Run("row2_ci_per_field_stamp_isolation_refuses_unstamped_sibling_field", func(t *testing.T) {
		bothMarks := map[string][]string{"body.region": {}, "body.tier": {}}
		prev := makeLearnWordMock("prev-gold", 1, `{"region":"eu","tier":"gold","currency":"USD"}`, `{"slot":"prev"}`, t1TS, true, bothMarks, "body.region")
		open1 := makeLearnWordMock("open-gold-1", 2, `{"region":"eu","tier":"gold","currency":"USD"}`, `{"slot":1}`, t2TS, true, bothMarks, "body.region")
		open2 := makeLearnWordMock("open-gold-2", 3, `{"region":"eu","tier":"gold","currency":"USD"}`, `{"slot":2}`, t2TS.Add(2*time.Millisecond), true, bothMarks, "body.region")
		open3 := makeLearnWordMock("open-silver-3", 4, `{"region":"us","tier":"silver","currency":"USD"}`, `{"slot":3}`, t2TS.Add(4*time.Millisecond), true, bothMarks, "body.region")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2, open3}, []*models.Mock{prev}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		// Stamp covers only body.region, NOT body.tier: changing body.tier to an
		// unseen value on a repeating cohort must still be refused.
		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"eu","tier":"bronze","currency":"USD"}`, false, true)
		if ok || served != nil {
			t.Fatalf("unstamped sibling body.tier must be refused even when body.region is stamped, got served=%v", served)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused sibling-field call must consume nothing, used=%v", db.used)
		}
	})

	t.Run("row3_ci_new_code_change_on_status_refused_with_field_name", func(t *testing.T) {
		mark := map[string][]string{"body.region": {}}
		openEU := makeLearnWordMock("open-eu", 1, `{"region":"eu","currency":"USD","status":"pending"}`, `{"ok":true}`, t2TS, true, mark, "body.region")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, diag, report := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"USD","status":"shipped"}`, false, true)
		if ok || served != nil {
			t.Fatalf("changed unmarked body.status (pending->shipped) must be refused, got served=%v", served)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused body.status call must consume nothing, used=%v", db.used)
		}
		if !diagOrReportNamesField(diag, report, "status", "body.status") {
			t.Fatalf("refusal diagnostic/report must name status / body.status; diag=%+v report=%+v", diag, report)
		}
	})

	t.Run("row4_ci_stable_currency_changed_later_refused", func(t *testing.T) {
		mark := map[string][]string{"body.region": {}}
		openEU := makeLearnWordMock("open-eu", 1, `{"region":"eu","currency":"USD","status":"pending"}`, `{"ok":true}`, t2TS, true, mark, "body.region")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, diag, report := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"EUR","status":"pending"}`, false, true)
		if ok || served != nil {
			t.Fatalf("changed stable body.currency (USD->EUR) must be refused, got served=%v", served)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused body.currency call must consume nothing, used=%v", db.used)
		}
		if !diagOrReportNamesField(diag, report, "currency", "body.currency") {
			t.Fatalf("refusal diagnostic/report must name currency / body.currency; diag=%+v report=%+v", diag, report)
		}
	})

	t.Run("precedence_exact_match_wins_first_without_learning", func(t *testing.T) {
		openEU := makeLearnWordMock("open-eu", 1, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"eu"}`, t2TS, true, nil, "")
		openUS := makeLearnWordMock("open-us", 2, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":"us"}`, t2TS.Add(2*time.Millisecond), true, nil, "")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU, openUS}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"USD","status":"pending"}`, true, false)
		if !ok || served == nil || served.Name != "open-us" {
			t.Fatalf("exact match open-us must win over earlier open-eu, got (ok=%v, served=%v)", ok, served)
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("exact match must persist 0 noise marks, got %v", db.savedNoise)
		}
	})

	t.Run("precedence_own_unused_new_id_only_wins_without_learning_plain_word", func(t *testing.T) {
		uuid1 := "550e8400-e29b-41d4-a716-446655440001"
		uuid2 := "550e8400-e29b-41d4-a716-446655440002"
		uuidLive := "550e8400-e29b-41d4-a716-446655440099"

		openEU := makeLearnWordMock("open-eu", 1, fmt.Sprintf(`{"region":"eu","req_id":%q,"currency":"USD"}`, uuid1), `{"slot":"eu"}`, t2TS, true, nil, "")
		openUS := makeLearnWordMock("open-us", 2, fmt.Sprintf(`{"region":"us","req_id":%q,"currency":"USD"}`, uuid2), `{"slot":"us"}`, t2TS.Add(2*time.Millisecond), true, nil, "")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU, openUS}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		liveBody := fmt.Sprintf(`{"region":"us","req_id":%q,"currency":"USD"}`, uuidLive)
		served, ok, _, _ := invokeLearnWordMatch(t, h, db, liveBody, true, false)
		if !ok || served == nil || served.Name != "open-us" {
			t.Fatalf("own unused new-ID-only match open-us must win without learning region, got (ok=%v, served=%v)", ok, served)
		}
		if _, learnedRegion := db.savedNoise["open-us"]["body.region"]; learnedRegion {
			t.Fatalf("new-ID-only match must never learn body.region, savedNoise=%v", db.savedNoise)
		}
		if _, learnedRegionEU := db.savedNoise["open-eu"]["body.region"]; learnedRegionEU {
			t.Fatalf("new-ID-only match must never learn on open-eu, savedNoise=%v", db.savedNoise)
		}
	})

	t.Run("veto_known_id_in_other_recording_stops_learning", func(t *testing.T) {
		idCases := []struct {
			name    string
			recVal  string
			liveVal string
		}{
			{name: "digits_id", recVal: "cust-11", liveVal: "cust-42"},
			{name: "email_addr", recVal: "bob@example.invalid", liveVal: "alice@example.invalid"},
			{name: "uuid_val", recVal: "550e8400-e29b-41d4-a716-446655440001", liveVal: "550e8400-e29b-41d4-a716-446655440002"},
			{name: "phone_val", recVal: "+1-415-555-0101", liveVal: "+1-415-555-0199"},
		}
		for _, tc := range idCases {
			t.Run(tc.name, func(t *testing.T) {
				// prev carries tc.liveVal on the same route with a different
				// currency ("EUR") so live ("USD") is not an exact match of prev,
				// forcing EvaluateLearnGuard's KnownInOther ID veto to fire on open.
				prev := makeLearnWordMock("prev-id", 1, fmt.Sprintf(`{"ref_code":%q,"currency":"EUR"}`, tc.liveVal), `{"ok":"prev"}`, t1TS, true, nil, "")
				open := makeLearnWordMock("open-id", 2, fmt.Sprintf(`{"ref_code":%q,"currency":"USD"}`, tc.recVal), `{"ok":"open"}`, t2TS, true, nil, "")

				db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open}, []*models.Mock{prev}, windows, nil)
				h := &HTTP{Logger: zap.NewNop()}

				served, ok, _, _ := invokeLearnWordMatch(t, h, db, fmt.Sprintf(`{"ref_code":%q,"currency":"USD"}`, tc.liveVal), true, false)
				if ok || served != nil {
					t.Fatalf("ID-shaped value %q known in another recording must stop learning and refuse, got served=%v", tc.liveVal, served)
				}
				if len(db.savedNoise) != 0 || len(db.used) != 0 {
					t.Fatalf("ID veto must persist 0 marks and consume nothing; savedNoise=%v used=%v", db.savedNoise, db.used)
				}
			})
		}

		t.Run("stranger_id_on_repeating_id_cohort_refused", func(t *testing.T) {
			prev := makeLearnWordMock("prev-24567", 1, `{"ref_code":"cust-24567","currency":"USD"}`, `{"ok":"prev"}`, t1TS, true, nil, "")
			open1 := makeLearnWordMock("open-24567-1", 2, `{"ref_code":"cust-24567","currency":"USD"}`, `{"ok":1}`, t2TS, true, nil, "")
			open2 := makeLearnWordMock("open-24567-2", 3, `{"ref_code":"cust-24567","currency":"USD"}`, `{"ok":2}`, t2TS.Add(2*time.Millisecond), true, nil, "")
			open3 := makeLearnWordMock("open-99999-3", 4, `{"ref_code":"cust-99999","currency":"USD"}`, `{"ok":3}`, t2TS.Add(4*time.Millisecond), true, nil, "")

			db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2, open3}, []*models.Mock{prev}, windows, nil)
			h := &HTTP{Logger: zap.NewNop()}

			served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"ref_code":"cust-66666","currency":"USD"}`, true, false)
			if ok || served != nil {
				t.Fatalf("stranger ID cust-66666 against repeating ID cohort must refuse, got served=%v", served)
			}
			if len(db.savedNoise) != 0 || len(db.used) != 0 {
				t.Fatalf("stranger ID refusal must persist 0 marks and consume nothing; savedNoise=%v used=%v", db.savedNoise, db.used)
			}
		})
	})

	t.Run("veto_plain_word_tenant_and_forbidden_fields_never_learned", func(t *testing.T) {
		forbiddenFields := []string{
			"tenant",
			"customer",
			"org",
			"company",
			"workspace",
			"account",
			"merchant",
			"brand",
			"partner",
			"slug",
			"role",
			"auth",
			"key",
			"path",
			"table",
		}
		for _, field := range forbiddenFields {
			t.Run(field, func(t *testing.T) {
				prev := makeLearnWordMock("prev-globex", 1, fmt.Sprintf(`{%q:"globex","currency":"EUR"}`, field), `{"ok":"prev"}`, t1TS, true, nil, "")
				open := makeLearnWordMock("open-acme", 2, fmt.Sprintf(`{%q:"acme","currency":"USD"}`, field), `{"ok":"open"}`, t2TS, true, nil, "")

				db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open}, []*models.Mock{prev}, windows, nil)
				h := &HTTP{Logger: zap.NewNop()}

				served, ok, _, _ := invokeLearnWordMatch(t, h, db, fmt.Sprintf(`{%q:"globex","currency":"USD"}`, field), true, false)
				if ok || served != nil {
					t.Fatalf("forbidden field %q with plain word acme->globex must never be learned, got served=%v", field, served)
				}
				if len(db.savedNoise) != 0 || len(db.used) != 0 {
					t.Fatalf("forbidden field %q must persist 0 marks and consume nothing; savedNoise=%v used=%v", field, db.savedNoise, db.used)
				}
			})
		}
	})

	t.Run("veto_inbound_value_never_learned_either_side", func(t *testing.T) {
		for _, side := range []struct {
			name       string
			inboundVal string
		}{
			{name: "live_value_from_inbound", inboundVal: "us"},
			{name: "recorded_value_from_inbound", inboundVal: "eu"},
		} {
			t.Run(side.name, func(t *testing.T) {
				ks := dynamicval.NewKnownSet()
				ks.AddInboundFieldValue("region", side.inboundVal)

				prevUS := makeLearnWordMock("prev-us", 1, `{"region":"us","currency":"EUR","status":"pending"}`, `{"ok":"prev"}`, t1TS, true, nil, "")
				openEU := makeLearnWordMock("open-eu", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"ok":"open"}`, t2TS, true, nil, "")

				db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU}, []*models.Mock{prevUS}, windows, ks)
				h := &HTTP{Logger: zap.NewNop()}

				served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"USD","status":"pending"}`, true, false)
				if ok || served != nil {
					t.Fatalf("%s: inbound value %q must never be learned, got served=%v", side.name, side.inboundVal, served)
				}
				if len(db.savedNoise) != 0 || len(db.used) != 0 {
					t.Fatalf("%s: inbound veto must persist 0 marks and consume nothing; savedNoise=%v used=%v", side.name, db.savedNoise, db.used)
				}
			})
		}
	})

	t.Run("order_two_own_unused_same_field_served_in_recorded_order_once", func(t *testing.T) {
		prevUS := makeLearnWordMock("prev-us", 1, `{"region":"us","currency":"EUR","status":"pending"}`, `{"slot":"prev-us"}`, t1TS, true, nil, "")
		prevAP := makeLearnWordMock("prev-ap", 2, `{"region":"ap","currency":"EUR","status":"pending"}`, `{"slot":"prev-ap"}`, t1TS.Add(2*time.Millisecond), true, nil, "")
		open1 := makeLearnWordMock("open-1", 3, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":1}`, t2TS, true, nil, "")
		open2 := makeLearnWordMock("open-2", 4, `{"region":"uk","currency":"USD","status":"pending"}`, `{"slot":2}`, t2TS.Add(5*time.Millisecond), true, nil, "")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2}, []*models.Mock{prevUS, prevAP}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		s1, ok1, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"USD","status":"pending"}`, true, false)
		if !ok1 || s1 == nil || s1.Name != "open-1" {
			t.Fatalf("first call must serve earliest recorded open-1, got (ok=%v, served=%v)", ok1, s1)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "open-1", "body.region")

		s2, ok2, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"ap","currency":"USD","status":"pending"}`, true, false)
		if !ok2 || s2 == nil || s2.Name != "open-2" {
			t.Fatalf("second call must serve next recorded open-2, got (ok=%v, served=%v)", ok2, s2)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "open-2", "body.region")

		// Third call after both own unused recordings are consumed must not reuse either.
		s3, ok3, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"ca","currency":"USD","status":"pending"}`, true, false)
		if ok3 || s3 != nil {
			t.Fatalf("third call after exhausting both own unused recordings must be refused, got served=%v", s3)
		}
	})

	t.Run("ambiguity_different_field_diff_tie_refused", func(t *testing.T) {
		open1 := makeLearnWordMock("open-1", 1, `{"label":"acme","region":"eu","currency":"USD"}`, `{"slot":1}`, t2TS, true, nil, "")
		open2 := makeLearnWordMock("open-2", 2, `{"label":"globex","region":"us","currency":"USD"}`, `{"slot":2}`, t2TS.Add(5*time.Millisecond), true, nil, "")

		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{open1, open2}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		// Live differs from open-1 on label and from open-2 on region (1-diff tie on different fields).
		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"label":"globex","region":"eu","currency":"USD"}`, true, false)
		if ok || served != nil {
			t.Fatalf("ambiguous 1-diff tie (label vs region) must be refused, got served=%v", served)
		}
		if len(db.savedNoise) != 0 || len(db.used) != 0 {
			t.Fatalf("ambiguous tie must persist 0 marks and consume nothing; savedNoise=%v used=%v", db.savedNoise, db.used)
		}
	})

	t.Run("pause_shift_plain_word_answered_by_other_pause_in_both_modes", func(t *testing.T) {
		for _, mode := range []struct {
			name   string
			detect bool
			strict bool
		}{
			{name: "auto_replay_detect_on", detect: true, strict: false},
			{name: "ci_strict_detect_off", detect: false, strict: true},
		} {
			t.Run(mode.name, func(t *testing.T) {
				p1Acme := makeLearnWordMock("pause1-acme", 1, `{"label":"acme","currency":"USD"}`, `{"pause":1}`, pause1TS, false, nil, "")
				p2Globex := makeLearnWordMock("pause2-globex", 2, `{"label":"globex","currency":"USD"}`, `{"pause":2}`, pause2TS, false, nil, "")

				// Currently in pause 1 (after test-1 ended, reached=2); pause 2's
				// recording is in the recorded set. Live sends pause 2's "globex"
				// shifted into pause 1: must be answered by pause2-globex with 0 marks.
				db := newLearnWordTestDB(false, true, 2, liveNow, []*models.Mock{p1Acme, p2Globex}, nil, windows, nil)
				h := &HTTP{Logger: zap.NewNop()}

				served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"label":"globex","currency":"USD"}`, mode.detect, mode.strict)
				if !ok || served == nil || served.Name != "pause2-globex" {
					t.Fatalf("%s: shifted pause plain word globex must be answered by pause2-globex, got (ok=%v, served=%v)", mode.name, ok, served)
				}
				if len(db.savedNoise) != 0 {
					t.Fatalf("%s: shifted pause plain word must persist 0 noise marks, got %v", mode.name, db.savedNoise)
				}
			})
		}
	})

	t.Run("pause_learns_never_recorded_word_on_present_pause_own_only", func(t *testing.T) {
		p1Acme := makeLearnWordMock("pause1-acme", 1, `{"label":"acme","currency":"USD"}`, `{"pause":1}`, pause1TS, false, nil, "")
		p2Globex := makeLearnWordMock("pause2-globex", 2, `{"label":"globex","currency":"USD"}`, `{"pause":2}`, pause2TS, false, nil, "")
		p1Acme.TestModeInfo.Lifetime = models.LifetimePerTest
		p2Globex.TestModeInfo.Lifetime = models.LifetimePerTest

		// Currently in pause 1 (reached=2); live sends a brand-new never-recorded
		// plain word "zephyr". Must serve and learn ONLY on present pause's own
		// recording pause1-acme, leaving pause2-globex untouched.
		db := newLearnWordTestDB(false, true, 2, liveNow, []*models.Mock{p1Acme, p2Globex}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"label":"zephyr","currency":"USD"}`, true, false)
		if !ok || served == nil || served.Name != "pause1-acme" {
			t.Fatalf("never-recorded word in pause 1 must learn on present pause own pause1-acme, got (ok=%v, served=%v)", ok, served)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "pause1-acme", "body.label")
		if db.used["pause2-globex"] {
			t.Fatalf("pause 1 learning must not consume pause2-globex")
		}
	})

	t.Run("before_first_test_app_startup_learns_nothing", func(t *testing.T) {
		bootEU := makeLearnWordMock("boot-eu", 1, `{"region":"eu","currency":"USD"}`, `{"boot":true}`, startupTS, false, nil, "")

		db := newLearnWordTestDB(false, false, 0, liveNow, []*models.Mock{bootEU}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"us","currency":"USD"}`, true, false)
		if ok || served != nil {
			t.Fatalf("before first test (app startup) must not learn plain-word drift, got served=%v", served)
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("before first test must persist 0 noise marks, got %v", db.savedNoise)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused startup call must consume nothing, used=%v", db.used)
		}
	})

	t.Run("yaml_round_trip_preserves_reqbodynoise_and_stamp_for_ci_replay", func(t *testing.T) {
		prevUS := makeLearnWordMock("prev-us", 1, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":"prev-1"}`, t1TS, true, nil, "")
		openEU := makeLearnWordMock("open-eu", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"open-2"}`, t2TS, true, nil, "")

		dbLearn := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{openEU}, []*models.Mock{prevUS}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		served, ok, _, _ := invokeLearnWordMatch(t, h, dbLearn, `{"region":"ap","currency":"USD","status":"pending"}`, true, false)
		if !ok || served == nil || served.Name != "open-eu" {
			t.Fatalf("pass-1 learn failed: ok=%v served=%v", ok, served)
		}
		assertOnlyLearnedFieldAndStamp(t, dbLearn, "open-eu", "body.region")

		// Marshal the learned mock to YAML and unmarshal back, verifying both
		// ReqBodyNoise and the per-field keployAutoLearnedNoise stamp survive
		// intact and drive CI strict replay with learning OFF.
		raw, err := yaml.Marshal(served)
		if err != nil {
			t.Fatalf("yaml.Marshal learned mock: %v", err)
		}
		var reloaded models.Mock
		if err := yaml.Unmarshal(raw, &reloaded); err != nil {
			t.Fatalf("yaml.Unmarshal learned mock: %v", err)
		}
		reloaded.TestModeInfo = openEU.TestModeInfo
		if _, hasNoise := reloaded.Spec.ReqBodyNoise["body.region"]; !hasNoise {
			t.Fatalf("YAML round-trip lost ReqBodyNoise[body.region]: %v", reloaded.Spec.ReqBodyNoise)
		}
		if got := reloaded.Spec.Metadata[learnWordAutoLearnedMetaKey]; got != "body.region" {
			t.Fatalf("YAML round-trip lost %s stamp: got %q", learnWordAutoLearnedMetaKey, got)
		}

		dbCI := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{&reloaded}, []*models.Mock{prevUS}, windows, nil)
		servedCI, okCI, _, _ := invokeLearnWordMatch(t, h, dbCI, `{"region":"ca","currency":"USD","status":"pending"}`, false, true)
		if !okCI || servedCI == nil || servedCI.Name != "open-eu" {
			t.Fatalf("CI strict replay after YAML reload must pass: ok=%v served=%v", okCI, servedCI)
		}
		if len(dbCI.savedNoise) != 0 {
			t.Fatalf("CI strict replay must persist 0 new marks, got %v", dbCI.savedNoise)
		}
	})

	t.Run("protocol_headers_handled_without_learning_reqbodynoise", func(t *testing.T) {
		rec := makeLearnWordMock("proto-hdr-1", 1, `{"region":"eu","currency":"USD"}`, `{"slot":"h1"}`, t1TS, true, nil, "")
		rec.Spec.HTTPReq.Header["Date"] = "Tue, 29 Dec 2026 10:00:11 GMT"
		rec.Spec.HTTPReq.Header["X-Request-Id"] = "req-rec-001"
		rec.Spec.HTTPReq.Header["Traceparent"] = "00-11111111111111111111111111111111-1111111111111111-01"
		rec.Spec.HTTPReq.Header["User-Agent"] = "Go-http-client/1.1"

		db := newLearnWordTestDB(true, true, 2, liveNow, []*models.Mock{rec}, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		body := `{"region":"eu","currency":"USD"}`
		u, _ := url.Parse("http://127.0.0.1:8097/orders")
		hdr := make(nethttp.Header)
		hdr.Set("Host", "127.0.0.1:8097")
		hdr.Set("Content-Type", "application/json")
		hdr.Set("Date", "Wed, 30 Dec 2026 10:00:11 GMT")
		hdr.Set("X-Request-Id", "req-live-999")
		hdr.Set("Traceparent", "00-22222222222222222222222222222222-2222222222222222-01")
		hdr.Set("User-Agent", "Go-http-client/2.0")
		input := &req{method: nethttp.MethodPost, url: u, header: hdr, body: []byte(body)}
		var how servedAs
		ok, served, _, err := h.matchServing(context.Background(), &how, input, db, db, nil, nil, nil, true, true, false, true, false)
		if err != nil {
			t.Fatalf("matchServing protocol headers error: %v", err)
		}
		if !ok || served == nil || served.Name != "proto-hdr-1" {
			t.Fatalf("protocol transport/trace headers must match without learning: ok=%v served=%v", ok, served)
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("protocol headers must never be learned into ReqBodyNoise, got %v", db.savedNoise)
		}
	})

	t.Run("ci_default_replay_nil_noise_engine_honours_stamped_and_refuses_unmarked", func(t *testing.T) {
		prevUS := makeLearnWordMock("prev-us", 1, `{"region":"us","currency":"USD","status":"pending"}`, `{"slot":"p1"}`, t1TS, false, nil, "")
		stampedEU := makeLearnWordMock("open-eu-stamped", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"eu"}`, t2TS, true,
			map[string][]string{"body.region": {}}, "body.region")
		db := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{stampedEU}, []*models.Mock{prevUS}, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}

		// Default CI replay: MockNoiseDetection=false, MockNoiseStrict=false -> n.noiseEngine == nil.
		served, ok, _, _ := invokeLearnWordMatch(t, h, db, `{"region":"ca","currency":"USD","status":"pending"}`, false, false)
		if !ok || served == nil || served.Name != "open-eu-stamped" {
			t.Fatalf("default CI replay (nil noiseEngine) must honour stamped mark: ok=%v served=%v", ok, served)
		}
		if len(db.savedNoise) != 0 {
			t.Fatalf("default CI replay must persist 0 new marks, got %v", db.savedNoise)
		}

		// Changing an unmarked stable field under default CI replay (nil noiseEngine) must refuse.
		stampedEU2 := makeLearnWordMock("open-eu-stamped2", 2, `{"region":"eu","currency":"USD","status":"pending"}`, `{"slot":"eu2"}`, t2TS, true,
			map[string][]string{"body.region": {}}, "body.region")
		db2 := newLearnWordTestDB(true, true, 3, liveNow, []*models.Mock{stampedEU2}, []*models.Mock{prevUS}, windows, nil)
		served2, ok2, _, _ := invokeLearnWordMatch(t, h, db2, `{"region":"ca","currency":"USD","status":"cancelled"}`, false, false)
		if ok2 || served2 != nil {
			t.Fatalf("default CI replay (nil noiseEngine) must refuse unmarked field drift: ok=%v served=%v", ok2, served2)
		}
	})

	t.Run("refused_mark_is_refused_answer_sole_own_and_equal_first", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}

		// Sole unused own recording with WHO field drift: guard refuses mark -> call refused.
		recAlice := makeLearnWordMock("own-alice", 1, `{"customer_id":"cust-alice","op":"get"}`, `{"owner":"alice"}`, t2TS, true, nil, "")
		dbWho := newLearnWordTestDB(true, true, 2, liveNow, []*models.Mock{recAlice}, nil, windows, nil)
		servedWho, okWho, _, _ := invokeLearnWordMatch(t, h, dbWho, `{"customer_id":"cust-bob","op":"get"}`, true, false)
		if okWho || servedWho != nil {
			t.Fatalf("refused WHO mark must refuse sole unused own recording: ok=%v served=%v", okWho, servedWho)
		}
		if len(dbWho.savedNoise) != 0 {
			t.Fatalf("refused WHO mark must persist 0 noise marks, got %v", dbWho.savedNoise)
		}

		// Equal own recording wins immediately with 0 marks learned.
		recShipped := makeLearnWordMock("own-shipped", 1, `{"op":"list","status":"shipped"}`, `{"rows":"shipped"}`, t2TS, true, nil, "")
		recPaid := makeLearnWordMock("own-paid", 2, `{"op":"list","status":"paid"}`, `{"rows":"paid"}`, t2TS.Add(time.Second), true, nil, "")
		dbEq := newLearnWordTestDB(true, true, 2, liveNow, []*models.Mock{recShipped, recPaid}, nil, windows, nil)
		servedEq, okEq, _, _ := invokeLearnWordMatch(t, h, dbEq, `{"op":"list","status":"paid"}`, true, false)
		if !okEq || servedEq == nil || servedEq.Name != "own-paid" {
			t.Fatalf("equal own recording must win first: ok=%v served=%v", okEq, servedEq)
		}
		if len(dbEq.savedNoise) != 0 {
			t.Fatalf("equal own match must learn 0 marks, got %v", dbEq.savedNoise)
		}
	})
}

// TestHTTP_LearnPick_Q21_30kRecordings_200ConcurrentCallers proves with exact
// load, JSON-decode, and index-build counters that strictPickPass1Learn and
// getOrBuildSameRouteFieldIndex at N=30,000 recordings on a route:
//  1. Build the same-route index at most ONCE under a 200-caller cold burst
//     (singleflight; never 200 x 30,000 = 6,000,000 loads or decodes).
//  2. Serve 200 concurrent warm callers with 0 route loads and O(1) JSON
//     decodes per call (<= 4 decodes/caller, never 30,000/caller).
func TestHTTP_LearnPick_Q21_30kRecordings_200ConcurrentCallers(t *testing.T) {
	const (
		totalMocks = 30000
		numCallers = 200
	)
	baseTS := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(2 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: baseTS, End: baseTS.Add(time.Minute)},
		{TestCase: "test-2", Start: baseTS.Add(10 * time.Minute), End: baseTS.Add(11 * time.Minute)},
	}

	pauseMocks := make([]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		ts := baseTS.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
		if i%2 == 1 {
			ts = baseTS.Add(12*time.Minute + time.Duration(i)*time.Microsecond)
		}
		body := fmt.Sprintf(`{"op":"sync","item":"item-%05d","region":"us"}`, i)
		pauseMocks[i] = makeLearnWordMock(
			fmt.Sprintf("pause-30k-%05d", i),
			i+1,
			body,
			fmt.Sprintf(`{"ok":%d}`, i),
			ts,
			false,
			nil,
			"",
		)
	}

	// Store exposes RecordedSetGen=1 (kept) and RangeRecordedSet over all 30k mocks.
	db := newLearnWordTestDB(false, true, 2, liveNow, nil, pauseMocks, windows, nil)
	h := &HTTP{Logger: zap.NewNop()}
	n := strictNoise{noiseEngine: mocknoise.New(h.MockNoise(), true, false)}

	var loads, decodes, builds atomic.Int64
	httpLearnRouteLoadsForTest.Store(&loads)
	httpLearnJSONDecodesForTest.Store(&decodes)
	httpLearnRouteBuildsForTest.Store(&builds)
	t.Cleanup(func() {
		httpLearnRouteLoadsForTest.Store(nil)
		httpLearnJSONDecodesForTest.Store(nil)
		httpLearnRouteBuildsForTest.Store(nil)
	})

	mkInput := func(body string) (*req, destination) {
		u, _ := url.Parse("http://127.0.0.1:8097/orders")
		hdr := make(nethttp.Header)
		hdr.Set("Host", "127.0.0.1:8097")
		hdr.Set("Content-Type", "application/json")
		in := &req{method: nethttp.MethodPost, url: u, header: hdr, body: []byte(body)}
		return in, destination{host: "127.0.0.1:8097"}
	}

	// 1. Cold burst: 200 concurrent callers arrive at once on a cold 30k route.
	startCold := time.Now()
	gateCold := make(chan struct{})
	var wg sync.WaitGroup
	for c := 0; c < numCallers; c++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gateCold
			in, live := mkInput(fmt.Sprintf(`{"op":"sync","item":"stranger-%05d","region":"eu"}`, idx))
			_, _, _, _ = h.strictPickPass1Learn(context.Background(), in, live, nil, nil, db, n, false, true)
		}(c)
	}
	close(gateCold)
	wg.Wait()
	coldDur := time.Since(startCold)

	coldLoads := loads.Load()
	coldDecodes := decodes.Load()
	coldBuilds := builds.Load()
	t.Logf("Q21 HTTP learn 30k cold 200 concurrent callers: builds=%d (cap=1), loads=%d (cap=%d), jsonDecodes=%d (cap=%d), wall=%v",
		coldBuilds, coldLoads, totalMocks, coldDecodes, totalMocks+numCallers*12, coldDur)
	if coldBuilds != 1 {
		t.Fatalf("cold 200-caller stampede on 30k route: builds=%d != 1 (singleflight required)", coldBuilds)
	}
	if coldLoads > int64(totalMocks) {
		t.Fatalf("cold 200-caller stampede on 30k route: loads=%d > %d", coldLoads, totalMocks)
	}
	if coldDecodes > int64(totalMocks+numCallers*12) {
		t.Fatalf("cold 200-caller stampede on 30k route: jsonDecodes=%d > %d", coldDecodes, totalMocks+numCallers*12)
	}

	// 2. Warm burst: 200 concurrent callers on the warmed 30k route (0 loads, O(1) decodes).
	loads.Store(0)
	decodes.Store(0)
	builds.Store(0)
	startWarm := time.Now()
	gateWarm := make(chan struct{})
	for c := 0; c < numCallers; c++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gateWarm
			in, live := mkInput(fmt.Sprintf(`{"op":"sync","item":"stranger-warm-%05d","region":"ap"}`, idx))
			_, _, _, _ = h.strictPickPass1Learn(context.Background(), in, live, nil, nil, db, n, false, true)
		}(c)
	}
	close(gateWarm)
	wg.Wait()
	warmDur := time.Since(startWarm)

	warmLoads := loads.Load()
	warmDecodes := decodes.Load()
	warmBuilds := builds.Load()
	t.Logf("Q21 HTTP learn 30k warm 200 concurrent callers: builds=%d, loads=%d, jsonDecodes=%d (%.2f/call), wall=%v",
		warmBuilds, warmLoads, warmDecodes, float64(warmDecodes)/float64(numCallers), warmDur)
	if warmBuilds != 0 || warmLoads != 0 {
		t.Fatalf("warm 200 callers on 30k route must not rebuild or reload: builds=%d loads=%d", warmBuilds, warmLoads)
	}
	if warmDecodes > int64(numCallers*12) {
		t.Fatalf("warm 200 callers on 30k route: jsonDecodes=%d > %d (must be O(1)/call)", warmDecodes, numCallers*12)
	}
	if warmDur > 5*time.Second {
		t.Fatalf("warm 200 callers on 30k route too slow: %v > 5s", warmDur)
	}
}
