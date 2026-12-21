package replay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	setfile "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.keploy.io/server/v3/pkg/templates"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// lazyFakes runs every suite whose TestDB is prTestDB with its sets read one
// test case at a time (KEPLOY_TEST_LAZY_CASES=1 go test ./pkg/service/replay/),
// so the whole RunTestSet suite can be run in both modes. Off, prTestDB
// declines the index and every set is read whole, as before.
var lazyFakes = os.Getenv("KEPLOY_TEST_LAZY_CASES") == "1"

func init() {
	if lazyFakes {
		// Every TestDB of these suites that can index is given as the index,
		// as a caller hands one over (LazyRun.Index).
		testIndexerOf = func(db TestDB) TestCaseIndexer {
			ix, _ := db.(TestCaseIndexer)
			return ix
		}
	}
}

// useLazyDB makes r read its sets through db, given explicitly as its index
// (LazyRun.Index).
func useLazyDB(r *Replayer, db *lazyDB) {
	r.testDB = db
	r.SetLazyRun(LazyRun{Index: db})
}

// TestCaseIndex is prTestDB's index when lazyFakes is on.
func (f *prTestDB) TestCaseIndex(_ context.Context, _ string, note func(*models.TestCase)) ([]*models.TestCase, bool, error) {
	if !lazyFakes {
		return nil, false, nil
	}
	return indexOf(f.cases, note), true, nil
}

// GetTestCase is a fresh copy of the named test case, as a read of its file
// is.
func (f *prTestDB) GetTestCase(_ context.Context, _ string, name string) (*models.TestCase, error) {
	return wholeCopyOf(f.cases, name)
}

// The harness's DBs that change what a set holds (GetTestCases) index what
// they hold: an index promoted from the prTestDB they embed would read every
// set as prTestDB's (TestCaseIndexer's note on wrappers).
func (d noCasesIn) TestCaseIndex(ctx context.Context, set string, note func(*models.TestCase)) ([]*models.TestCase, bool, error) {
	cases, err := d.GetTestCases(ctx, set)
	return indexOfSet(cases, note, err)
}
func (d setsDB) TestCaseIndex(ctx context.Context, set string, note func(*models.TestCase)) ([]*models.TestCase, bool, error) {
	cases, err := d.GetTestCases(ctx, set)
	return indexOfSet(cases, note, err)
}
func (d namedSetsDB) TestCaseIndex(ctx context.Context, set string, note func(*models.TestCase)) ([]*models.TestCase, bool, error) {
	cases, err := d.GetTestCases(ctx, set)
	return indexOfSet(cases, note, err)
}

// indexOfSet is a set's index from what GetTestCases gave, when lazyFakes is
// on.
func indexOfSet(cases []*models.TestCase, note func(*models.TestCase), err error) ([]*models.TestCase, bool, error) {
	if !lazyFakes {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return indexOf(cases, note), true, nil
}

// indexOf is each case's index entry, as testdb's TestCaseIndex gives it,
// each case given to note first.
func indexOf(cases []*models.TestCase, note func(*models.TestCase)) []*models.TestCase {
	out := make([]*models.TestCase, 0, len(cases))
	for _, tc := range cases {
		if note != nil {
			note(tc)
		}
		out = append(out, testdb.IndexCopy(tc))
	}
	return out
}

// wholeCopyOf is a copy of the case named name, its maps its own, as a read
// of the case's file gives a test case that shares nothing with another.
func wholeCopyOf(cases []*models.TestCase, name string) (*models.TestCase, error) {
	for _, tc := range cases {
		if tc.Name != name {
			continue
		}
		c := *tc
		c.HTTPReq.Header = maps.Clone(tc.HTTPReq.Header)
		c.HTTPResp.Header = maps.Clone(tc.HTTPResp.Header)
		c.Noise = maps.Clone(tc.Noise)
		c.Assertions = maps.Clone(tc.Assertions)
		c.HTTPResp.StreamBody = slices.Clone(tc.HTTPResp.StreamBody)
		return &c, nil
	}
	return nil, fmt.Errorf("open %s.yaml: %w", name, fs.ErrNotExist)
}

// eagerOnly is a TestDB that offers no index: RunTestSet reads its sets
// whole, today's path.
type eagerOnly struct{ TestDB }

// lazyDB is a TestDB with the index (TestCaseIndexer) on always. It counts
// the reads of each kind, and, with trackLive, how many test cases read
// whole are still reachable when the next one is read.
type lazyDB struct {
	prTestDB
	mu         sync.Mutex
	indexCalls int
	wholeCalls int
	loads      map[string]int
	trackLive  bool
	live       []weak.Pointer[models.TestCase]
	maxLive    int
	// change, when set, is what the named test case's file holds on its
	// n-th read (n from 1): nil and an error for a file gone, or another
	// test case.
	change func(name string, n int, tc *models.TestCase) (*models.TestCase, error)
	// interrupted makes the set one an interrupted keploy templatize left
	// (interruptedSets).
	interrupted bool
	// index is the last index the DB gave.
	index []*models.TestCase
}

func (d *lazyDB) GetTestCases(ctx context.Context, id string) ([]*models.TestCase, error) {
	d.mu.Lock()
	d.wholeCalls++
	d.mu.Unlock()
	return d.prTestDB.GetTestCases(ctx, id)
}

func (d *lazyDB) TestCaseIndex(_ context.Context, _ string, note func(*models.TestCase)) ([]*models.TestCase, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.indexCalls++
	d.index = indexOf(d.cases, note)
	return d.index, true, nil
}

func (d *lazyDB) GetTestCase(_ context.Context, _ string, name string) (*models.TestCase, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.trackLive {
		runtime.GC()
		alive := 0
		for _, p := range d.live {
			if p.Value() != nil {
				alive++
			}
		}
		d.maxLive = max(d.maxLive, alive)
	}
	if d.loads == nil {
		d.loads = map[string]int{}
	}
	d.loads[name]++
	tc, err := wholeCopyOf(d.cases, name)
	if err != nil {
		return nil, err
	}
	if d.change != nil {
		if tc, err = d.change(name, d.loads[name], tc); err != nil {
			return nil, err
		}
	}
	if d.trackLive && tc != nil {
		d.live = append(d.live, weak.Make(tc))
	}
	return tc, nil
}

func (d *lazyDB) Interrupted(context.Context, string) error {
	if d.interrupted {
		return fmt.Errorf("%w: test-set-0 holds test-1.yaml.tmp", setfile.ErrReplaceInterrupted)
	}
	return nil
}

func (d *lazyDB) totalLoads() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.loads {
		n += c
	}
	return n
}

// comparable is r without what differs between two runs of the same set:
// its times, and the paths of the harness's directory.
func comparable(r models.TestResult) models.TestResult {
	r.Started, r.Completed, r.TimeTaken = 0, 0, ""
	r.TestCasePath, r.MockPath = "", ""
	// Header rows come in map order.
	r.Result.HeadersResult = slices.Clone(r.Result.HeadersResult)
	slices.SortFunc(r.Result.HeadersResult, func(a, b models.HeaderResult) int {
		return strings.Compare(a.Expected.Key, b.Expected.Key)
	})
	// The app's Date is the second it answered in.
	for i, h := range r.Result.HeadersResult {
		if strings.EqualFold(h.Actual.Key, "Date") {
			r.Result.HeadersResult[i].Actual.Value = nil
		}
	}
	if d := r.Res.Header["Date"]; d != "" {
		r.Res.Header = maps.Clone(r.Res.Header)
		delete(r.Res.Header, "Date")
	}
	return r
}

// resultsOf is a run's results by test case, each comparable.
func resultsOf(rs []models.TestResult) map[string]models.TestResult {
	out := map[string]models.TestResult{}
	for _, r := range rs {
		out[r.TestCaseID] = comparable(r)
	}
	return out
}

// assertSameRun fails when the lazy run's status, results or report totals
// are not the eager run's.
func assertSameRun(t *testing.T, eagerStatus, lazyStatus models.TestSetStatus, eager, lazy *prReportDB) {
	t.Helper()
	if eagerStatus != lazyStatus {
		t.Errorf("the set read one test case at a time ended %s; read whole, %s", lazyStatus, eagerStatus)
	}
	e, l := resultsOf(eager.results), resultsOf(lazy.results)
	if len(e) == 0 {
		t.Fatal("the eager run wrote no result: the comparison would prove nothing")
	}
	if !reflect.DeepEqual(slices.Sorted(maps.Keys(e)), slices.Sorted(maps.Keys(l))) {
		t.Fatalf("results for %v read lazily; %v read whole", slices.Sorted(maps.Keys(l)), slices.Sorted(maps.Keys(e)))
	}
	for name, er := range e {
		if lr := l[name]; !reflect.DeepEqual(er, lr) {
			t.Errorf("%s: the result read lazily is\n%+v\nread whole\n%+v", name, lr, er)
		}
	}
	if (eager.report == nil) != (lazy.report == nil) {
		t.Fatalf("one run wrote a report and the other did not")
	}
	if eager.report != nil {
		er, lr := *eager.report, *lazy.report
		if er.Status != lr.Status || er.Total != lr.Total || er.Success != lr.Success || er.Failure != lr.Failure || er.Ignored != lr.Ignored || er.Obsolete != lr.Obsolete {
			t.Errorf("report read lazily: %s total %d pass %d fail %d ignored %d obsolete %d; read whole: %s total %d pass %d fail %d ignored %d obsolete %d",
				lr.Status, lr.Total, lr.Success, lr.Failure, lr.Ignored, lr.Obsolete, er.Status, er.Total, er.Success, er.Failure, er.Ignored, er.Obsolete)
		}
	}
}

// A set read one test case at a time runs as the set read whole does: the
// same status, results and report, for a plain set, one with streamed test
// cases, a selection, an ignored test case and a failing one.
func TestRunTestSetLazyMatchesEager(t *testing.T) {
	scenarios := []struct {
		name string
		tune func(h *prRun)
	}{
		{name: "plain", tune: func(*prRun) {}},
		{name: "streamed test cases", tune: func(h *prRun) { h.streaming("test-2", "test-4") }},
		{name: "a selection", tune: func(h *prRun) {
			h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-1", "test-3"}}
		}},
		{name: "a selection naming a test case not on disk", tune: func(h *prRun) {
			h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-2", "test-9"}}
		}},
		{name: "an ignored test case", tune: func(h *prRun) {
			h.replayer.config.Test.IgnoredTests = map[string][]string{"test-set-0": {"test-2"}}
		}},
		{name: "a failing test case", tune: func(h *prRun) {
			h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"test-3": true}}
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			eager := newPartialRunHarness(t, 4, 0)
			sc.tune(eager)
			eager.replayer.testDB = eagerOnly{&prTestDB{cases: eager.cases}}
			eagerStatus := eager.run(t)

			lazy := newPartialRunHarness(t, 4, 0)
			// The same test cases, so the two runs compare.
			lazy.cases = eager.cases
			lazy.instr.cases = eager.cases
			sc.tune(lazy)
			db := &lazyDB{prTestDB: prTestDB{cases: eager.cases}}
			useLazyDB(lazy.replayer, db)
			lazyStatus := lazy.run(t)

			if db.indexCalls != 1 || db.wholeCalls != 0 {
				t.Fatalf("the lazy run read the index %d times and the set whole %d times; want 1 and 0", db.indexCalls, db.wholeCalls)
			}
			assertSameRun(t, eagerStatus, lazyStatus, eager.report, lazy.report)
		})
	}
}

// A templated set read one test case at a time runs as the set read whole:
// the template check reads each test case as it reaches it, a producer's
// capture reaches the later request, and a refused placeholder fails its test
// case unsent with the same reason.
func TestRunTestSetLazyTemplatedMatchesEager(t *testing.T) {
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			writeJSON(w, http.StatusOK, `{"token":"T1live0001"}`)
		})
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			if r.Header.Get("Authorization") != "Bearer T1live0001" {
				writeJSON(w, http.StatusUnauthorized, `{"error":"bad token"}`)
				return
			}
			writeJSON(w, http.StatusOK, `{"orders":[]}`)
		})
	})
	tmpl := map[string]interface{}{"token": "T0rec00001"}
	cases := func() []*models.TestCase {
		return []*models.TestCase{
			tmplCase(1, app.addr, "POST", "/login", map[string]string{"Content-Type": "application/json"}, `{"user":"alice"}`,
				recorded(200, nil, `{"token":"{{capture string .token}}"}`, tmpl)),
			tmplCase(2, app.addr, "GET", "/orders", map[string]string{"Authorization": "Bearer {{string .token}}"}, "",
				recorded(200, nil, `{"orders":[]}`, nil)),
			// A capture without a type is refused: the test case fails unsent.
			tmplCase(3, app.addr, "POST", "/login", map[string]string{"Content-Type": "application/json"}, `{"user":"bob"}`,
				recorded(200, nil, `{"token":"{{capture .token}}"}`, tmpl)),
		}
	}
	run := func(db func([]*models.TestCase) TestDB) (models.TestSetStatus, *prReportDB) {
		conf := &tmplConf{stored: models.TestSet{Template: tmpl}}
		cs := cases()
		h := newTmplHarness(t, conf, cs, nil)
		h.r.testDB = db(cs)
		if l, ok := h.r.testDB.(*lazyDB); ok {
			h.r.SetLazyRun(LazyRun{Index: l})
		}
		return h.run(t), h.report
	}
	eagerStatus, eager := run(func(cs []*models.TestCase) TestDB { return eagerOnly{&prTestDB{cases: cs}} })
	var ldb *lazyDB
	lazyStatus, lazy := run(func(cs []*models.TestCase) TestDB {
		ldb = &lazyDB{prTestDB: prTestDB{cases: cs}}
		return ldb
	})
	assertSameRun(t, eagerStatus, lazyStatus, eager, lazy)
	res := resultsOf(lazy.results)
	if res["test-2"].Status != models.TestStatusPassed {
		t.Errorf("the producer's capture did not reach the later request read lazily: test-2 %s", res["test-2"].Status)
	}
	if !hasCategory(lazy.results[slices.IndexFunc(lazy.results, func(r models.TestResult) bool { return r.TestCaseID == "test-3" })], models.TemplateVariable) {
		t.Errorf("the refused placeholder did not fail test-3 as TEMPLATE_VARIABLE read lazily: %+v", res["test-3"])
	}
	// A test case a body of which holds template text is read whole twice:
	// by the template check, and when the loop runs it. test-2's
	// placeholder is in a header, which the index holds: it is read once.
	for name, want := range map[string]int{"test-1": 2, "test-2": 1, "test-3": 2} {
		if ldb.loads[name] != want {
			t.Errorf("%s was read whole %d times; want %d", name, ldb.loads[name], want)
		}
	}
}

// A set refused whole (an interrupted keploy templatize left it) gives each
// test case its row, with its whole request, read one at a time.
func TestRunTestSetLazyRefusedSetMatchesEager(t *testing.T) {
	eager := newPartialRunHarness(t, 3, 0)
	for _, tc := range eager.cases {
		tc.HTTPReq.Body = `{"order":"` + tc.Name + `"}`
	}
	eager.replayer.testDB = &interruptedEager{lazyDB{prTestDB: prTestDB{cases: eager.cases}, interrupted: true}}
	eagerStatus := eager.run(t)

	lazy := newPartialRunHarness(t, 3, 0)
	db := &lazyDB{prTestDB: prTestDB{cases: eager.cases}, interrupted: true}
	useLazyDB(lazy.replayer, db)
	lazyStatus := lazy.run(t)
	if lazyStatus != models.TestSetStatusFailed {
		t.Fatalf("an interrupted set ended %s; want FAILED", lazyStatus)
	}
	assertSameRun(t, eagerStatus, lazyStatus, eager.report, lazy.report)
	for _, r := range lazy.report.results {
		if !strings.Contains(r.Req.Body, r.TestCaseID) {
			t.Errorf("%s: the refused row's request has body %q; want the whole request", r.TestCaseID, r.Req.Body)
		}
	}
}

// interruptedEager is an interrupted set read whole: lazyDB's Interrupted,
// no index.
type interruptedEager struct{ db lazyDB }

func (d *interruptedEager) GetAllTestSetIDs(ctx context.Context) ([]string, error) {
	return d.db.GetAllTestSetIDs(ctx)
}
func (d *interruptedEager) GetTestCases(ctx context.Context, id string) ([]*models.TestCase, error) {
	return d.db.prTestDB.GetTestCases(ctx, id)
}
func (d *interruptedEager) UpdateTestCase(context.Context, *models.TestCase, string, bool) error {
	return nil
}
func (d *interruptedEager) DeleteTests(context.Context, string, []string) error { return nil }
func (d *interruptedEager) DeleteTestSet(context.Context, string) error         { return nil }
func (d *interruptedEager) Interrupted(ctx context.Context, id string) error {
	return d.db.Interrupted(ctx, id)
}

// A set read one test case at a time holds one test case whole at a time:
// when each is read, the ones read before it are gone (the last one may not
// be collected yet).
func TestRunTestSetLazyHoldsOneCaseAtATime(t *testing.T) {
	h := newPartialRunHarness(t, 8, 0)
	h.streaming("test-7")
	db := &lazyDB{prTestDB: prTestDB{cases: h.cases}, trackLive: true}
	useLazyDB(h.replayer, db)
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("the set ended %s; want PASSED", status)
	}
	// No body holds template text: the check reads the index, and the run
	// reads each test case whole once.
	if got := db.totalLoads(); got != 8 {
		t.Errorf("read %d test cases whole; want 8, one each, by the run", got)
	}
	if db.maxLive > 1 {
		t.Errorf("up to %d test cases read whole were still held when the next was read; want at most 1", db.maxLive)
	}
}

// Under RetryPassing the set is read whole: a retry cycle sends again the
// test case BeforeTestCaseRun changed in place, which a read of its file
// would not hold.
func TestRunTestSetLazyOffUnderRetryPassing(t *testing.T) {
	h := newPartialRunHarness(t, 3, 0)
	h.replayer.config.RetryPassing = true
	db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
	useLazyDB(h.replayer, db)
	h.run(t)
	if db.indexCalls != 0 || db.wholeCalls != 1 || db.totalLoads() != 0 {
		t.Fatalf("under RetryPassing the run read the index %d times, the set whole %d times and %d test cases one at a time; want 0, 1, 0",
			db.indexCalls, db.wholeCalls, db.totalLoads())
	}
}

// A test case whose file changed (or went) after the set loaded fails alone,
// unsent, with the reason; the set goes on and its other test cases pass.
func TestRunTestSetLazyChangedFileFailsAlone(t *testing.T) {
	h := newPartialRunHarness(t, 4, 0)
	db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
	// The run's read of each (no body holds template text, so the template
	// check reads none) finds the file changed.
	db.change = func(name string, _ int, tc *models.TestCase) (*models.TestCase, error) {
		switch name {
		case "test-2":
			tc.HTTPReq.Timestamp = tc.HTTPReq.Timestamp.Add(time.Hour)
			return tc, nil
		case "test-3":
			return nil, fmt.Errorf("open test-3.yaml: %w", fs.ErrNotExist)
		}
		return tc, nil
	}
	useLazyDB(h.replayer, db)
	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if err != nil {
		t.Fatalf("RunTestSet returned %v; a changed file fails its test case, not the run", err)
	}
	if status != models.TestSetStatusFailed {
		t.Errorf("the set ended %s; want FAILED", status)
	}
	res := resultsOf(h.report.results)
	for _, name := range []string{"test-1", "test-4"} {
		if res[name].Status != models.TestStatusPassed {
			t.Errorf("%s %s; want PASSED: one test case's file changing fails no other", name, res[name].Status)
		}
	}
	for _, name := range []string{"test-2", "test-3"} {
		r, ok := res[name]
		if !ok || r.Status != models.TestStatusFailed {
			t.Fatalf("%s: %+v; want FAILED", name, r)
		}
		if !hasCategory(r, models.TestCaseRefused) || len(r.TemplateFailures) != 1 ||
			!strings.Contains(r.TemplateFailures[0].Why, errTestCaseChanged.Error()) {
			t.Errorf("%s: failed with %+v; want TEST_CASE_REFUSED saying %q", name, r.TemplateFailures, errTestCaseChanged)
		}
	}
	if why := res["test-3"].TemplateFailures; len(why) == 1 && !strings.Contains(why[0].Why, fs.ErrNotExist.Error()) {
		t.Errorf("test-3's reason %q does not say its file is gone", why[0].Why)
	}
}

// The template check reads a set's index as it reads the whole set: the
// same refusals, places, undefined keys and sends, for test cases with
// template text in their bodies (read whole) and without (read from the
// index), streamed, gRPC, form and header ones among them.
func TestCheckOrderReadsTheIndexAlike(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(i int, mut func(tc *models.TestCase)) *models.TestCase {
		tc := &models.TestCase{Kind: models.HTTP, Name: fmt.Sprintf("test-%d", i),
			HTTPReq:  models.HTTPReq{Method: "POST", URL: "http://app/x", Header: map[string]string{}, Timestamp: at.Add(time.Duration(i) * time.Second)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Timestamp: at.Add(time.Duration(i)*time.Second + time.Millisecond)}}
		mut(tc)
		return tc
	}
	cases := []*models.TestCase{
		mk(1, func(tc *models.TestCase) { tc.HTTPResp.Body = `{"token":"{{capture string .token}}","n":1}` }),
		mk(2, func(tc *models.TestCase) {
			tc.HTTPReq.Header["Authorization"] = "Bearer {{string .token}}"
			tc.HTTPReq.Body = `{"plain":"body"}`
			tc.HTTPResp.Body = `{"orders":[1,2]}`
		}),
		mk(3, func(tc *models.TestCase) {
			tc.HTTPReq.Body = `{"who":"{{string .missing}}","expr":"{{ .id | print }}"}`
		}),
		mk(4, func(tc *models.TestCase) { tc.HTTPReq.URL = "http://app/orders/%7B%7Bstring%20.token%7D%7D" }),
		mk(5, func(tc *models.TestCase) {
			tc.HTTPReq.Form = []models.FormData{{Key: "user", Values: []string{"{{string .token}}"}}}
		}),
		mk(6, func(tc *models.TestCase) {
			tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
			tc.HTTPResp.StreamBody = []models.HTTPStreamChunk{{Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"t":"{{string .token}}"}`}}}}
		}),
		mk(7, func(tc *models.TestCase) {
			tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
			tc.HTTPResp.StreamBody = []models.HTTPStreamChunk{{Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"t":"plain"}`}}}}
			tc.HTTPResp.Header["X-Token"] = "{{capture string .token}}"
		}),
		mk(8, func(tc *models.TestCase) {
			tc.Kind = models.GRPC_EXPORT
			tc.GrpcReq = models.GrpcReq{Timestamp: tc.HTTPReq.Timestamp,
				Headers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"authorization": "{{string .token}}"}},
				Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"id":"{{string .token}}"}`}}
			tc.GrpcResp = models.GrpcResp{Timestamp: tc.HTTPResp.Timestamp, Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`}}
		}),
		mk(9, func(tc *models.TestCase) {
			tc.Assertions = map[models.AssertionType]interface{}{models.StatusCode: 200}
		}),
	}
	run := templates.NewRun(prLogger(), map[string]interface{}{"token": "T0rec00001"}, nil)
	opts := templates.CheckOptions{IgnoreOrdering: true, Streaming: pkg.IsHTTPStreamingTestCase}
	want := run.Check(cases, opts)

	db := &lazyDB{prTestDB: prTestDB{cases: cases}}
	templated := map[string]bool{}
	index, _, _ := db.TestCaseIndex(context.Background(), "s", func(tc *models.TestCase) {
		if templates.BodiesHoldTemplateText(tc) {
			templated[tc.Name] = true
		}
	})
	l := &lazyCases{db: db, testSetID: "s", logger: prLogger(), templated: templated}
	got := templates.NewRun(prLogger(), map[string]interface{}{"token": "T0rec00001"}, nil).CheckSeq(l.checkOrder(context.Background(), index), opts)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the check over the index:\n%+v\nover the whole set:\n%+v", got, want)
	}
	if len(want.Refused) == 0 || len(want.Undefined) == 0 || len(want.Places) == 0 {
		t.Fatalf("the set exercises too little of the check: %+v", want)
	}
	// Only the test cases with template text in a body were read whole.
	for name, n := range db.loads {
		if !templated[name] || n != 1 {
			t.Errorf("%s was read whole %d times (template text in a body: %v)", name, n, templated[name])
		}
	}
	for _, name := range []string{"test-1", "test-3", "test-5", "test-6", "test-8"} {
		if db.loads[name] != 1 {
			t.Errorf("%s holds template text in a body and was read whole %d times; want 1", name, db.loads[name])
		}
	}
}

// whole fails, with errTestCaseChanged, for a test case whose name, kind or
// recorded times differ from its index entry's, and carries IsLast over.
func TestLazyCasesWhole(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := &models.TestCase{Name: "test-1", Kind: models.HTTP,
		HTTPReq: models.HTTPReq{Timestamp: at, Body: "b"}, HTTPResp: models.HTTPResp{Timestamp: at.Add(time.Second)}}
	for _, c := range []struct {
		name   string
		change func(*models.TestCase)
		ok     bool
	}{
		{"unchanged", func(*models.TestCase) {}, true},
		{"its body changed", func(tc *models.TestCase) { tc.HTTPReq.Body = "other" }, true},
		{"another name", func(tc *models.TestCase) { tc.Name = "test-9" }, false},
		{"another kind", func(tc *models.TestCase) { tc.Kind = models.GRPC_EXPORT }, false},
		{"another request time", func(tc *models.TestCase) { tc.HTTPReq.Timestamp = at.Add(time.Minute) }, false},
		{"another response time", func(tc *models.TestCase) { tc.HTTPResp.Timestamp = at.Add(time.Minute) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := &lazyDB{prTestDB: prTestDB{cases: []*models.TestCase{base}},
				change: func(_ string, _ int, tc *models.TestCase) (*models.TestCase, error) { c.change(tc); return tc, nil }}
			l := &lazyCases{db: db, testSetID: "s", logger: prLogger()}
			slim := testdb.IndexCopy(base)
			slim.IsLast = true
			tc, err := l.whole(context.Background(), slim)
			if c.ok {
				if err != nil || tc == nil || !tc.IsLast || tc.HTTPReq.Body == "" {
					t.Fatalf("whole = %+v, %v; want the whole test case, IsLast carried over", tc, err)
				}
				return
			}
			if !errors.Is(err, errTestCaseChanged) {
				t.Fatalf("whole = %v; want errTestCaseChanged", err)
			}
		})
	}
	var nilLazy *lazyCases
	if tc, err := nilLazy.whole(context.Background(), base); tc != base || err != nil {
		t.Fatal("a set read whole does not give back the test case it is given")
	}
	if nilLazy.wholeOr(context.Background(), base) != base {
		t.Fatal("wholeOr of a set read whole does not give back the test case it is given")
	}
}

// caseChangingHooks are prHooks with a BeforeTestCaseRun that changes each test
// case in place, as a decrypting hook does: its request time, URL and a
// header. sentLast, when set, collects the test cases sent as the run's last
// (KEPLOY-LAST-TESTCASE).
type caseChangingHooks struct {
	prHooks
	sentLast *[]string
	// sent, when set, collects every test case sent.
	sent *[]string
}

func (h caseChangingHooks) BeforeTestCaseRun(_ context.Context, tc *models.TestCase, _ string) error {
	tc.HTTPReq.Timestamp = tc.HTTPReq.Timestamp.Add(-time.Hour)
	tc.HTTPReq.URL += "?decrypted=1"
	tc.HTTPReq.Header = maps.Clone(tc.HTTPReq.Header)
	if tc.HTTPReq.Header == nil {
		tc.HTTPReq.Header = map[string]string{}
	}
	tc.HTTPReq.Header["X-Decrypted"] = "1"
	// In place, in the map the test case holds.
	if tc.HTTPResp.Header != nil {
		tc.HTTPResp.Header["X-Seen"] = "1"
	}
	return nil
}

func (h caseChangingHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, id string) (interface{}, error) {
	if tc.IsLast && h.sentLast != nil {
		*h.sentLast = append(*h.sentLast, tc.Name)
	}
	if h.sent != nil {
		*h.sent = append(*h.sent, tc.Name)
	}
	return h.prHooks.SimulateRequest(ctx, tc, id)
}

// What BeforeTestCaseRun and the base path change of a test case is what the
// set reads of it after its tests, read lazily as read whole: the index
// entry holds the changed request time, URL and headers, so the post-loop
// readers (startup cutoff, held mocks, repeats, settled verdicts) read what
// they read of a set read whole. A streamed test case, which a set read whole
// sends as a copy sharing only its maps, keeps its recorded time and URL in
// both.
func TestRunTestSetLazyKeepsWhatTheHooksChange(t *testing.T) {
	eager := newPartialRunHarness(t, 4, 0)
	for _, tc := range eager.cases {
		tc.HTTPResp.Header = map[string]string{"Content-Type": "application/json"}
	}
	eager.streaming("test-3")
	// Each run changes its own test cases: the lazy run's are copies.
	lazyCases := make([]*models.TestCase, 0, len(eager.cases))
	for _, tc := range eager.cases {
		c, _ := wholeCopyOf(eager.cases, tc.Name)
		lazyCases = append(lazyCases, c)
	}
	// The base path changes each sent test case's URL too.
	base := "http://127.0.0.1:1/base"
	eager.replayer.config.Test.BasePath = base
	eager.replayer.hookImpl = caseChangingHooks{}
	eager.replayer.testDB = eagerOnly{&prTestDB{cases: eager.cases}}
	eagerStatus := eager.run(t)

	lazy := newPartialRunHarness(t, 4, 0)
	lazy.cases, lazy.instr.cases = lazyCases, lazyCases
	lazy.replayer.config.Test.BasePath = base
	lazy.replayer.hookImpl = caseChangingHooks{}
	db := &lazyDB{prTestDB: prTestDB{cases: lazyCases}}
	useLazyDB(lazy.replayer, db)
	lazyStatus := lazy.run(t)

	assertSameRun(t, eagerStatus, lazyStatus, eager.report, lazy.report)
	if len(db.index) != len(eager.cases) {
		t.Fatalf("the lazy run indexed %d test cases; want %d", len(db.index), len(eager.cases))
	}
	for i, entry := range db.index {
		want := testdb.IndexCopy(eager.cases[i])
		if !reflect.DeepEqual(entry, want) {
			t.Errorf("%s: after the run the set read lazily holds\n%+v\nread whole\n%+v", entry.Name, entry, want)
		}
	}
	if !strings.HasPrefix(db.index[0].HTTPReq.URL, base) || !strings.Contains(db.index[0].HTTPReq.URL, "decrypted=1") || db.index[0].HTTPReq.Header["X-Decrypted"] != "1" {
		t.Errorf("the hook's change is not on the index entry: %+v", db.index[0].HTTPReq)
	}
	if db.index[2].HTTPResp.Header["X-Seen"] != "1" || strings.Contains(db.index[2].HTTPReq.URL, "decrypted") {
		t.Errorf("the streamed test case's entry: %+v; want its maps changed in place, its URL as recorded, as read whole", db.index[2].HTTPReq)
	}
}

// When the run's last test case cannot be read whole, the one sent before
// it carries KEPLOY-LAST-TESTCASE: a request still finalizes the run.
func TestRunTestSetLazyUnreadableLastTestLeavesTheHeaderToTheOneBefore(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", streamed), func(t *testing.T) {
			h := newPartialRunHarness(t, 4, 0)
			if streamed {
				h.streaming("test-3", "test-4")
			}
			h.replayer.noLaterSetRuns = true
			var last []string
			h.replayer.hookImpl = caseChangingHooks{sentLast: &last}
			db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
			db.change = func(name string, _ int, tc *models.TestCase) (*models.TestCase, error) {
				if name == "test-4" {
					return nil, fmt.Errorf("open test-4.yaml: %w", fs.ErrNotExist)
				}
				return tc, nil
			}
			useLazyDB(h.replayer, db)
			h.run(t)
			if !reflect.DeepEqual(last, []string{"test-3"}) {
				t.Fatalf("sent as the run's last: %v; want [test-3], the last test case the run sends", last)
			}
			if r := resultsOf(h.report.results)["test-4"]; r.Status != models.TestStatusFailed {
				t.Errorf("test-4 %s; want FAILED unsent", r.Status)
			}
		})
	}
}

// A templated test case the template check cannot read whole is refused: it
// fails unsent even when the run could read it later, since it was never
// checked.
func TestRunTestSetLazyTestCaseTheCheckCannotReadFailsUnsent(t *testing.T) {
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			writeJSON(w, http.StatusOK, `{"token":"T1live0001"}`)
		})
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			writeJSON(w, http.StatusOK, `{"ok":true}`)
		})
	})
	tmpl := map[string]interface{}{"token": "T0rec00001"}
	cs := []*models.TestCase{
		tmplCase(1, app.addr, "POST", "/login", map[string]string{"Content-Type": "application/json"}, `{"user":"alice"}`,
			recorded(200, nil, `{"token":"{{capture string .token}}"}`, tmpl)),
		tmplCase(2, app.addr, "GET", "/health", nil, "", recorded(200, nil, `{"ok":true}`, nil)),
	}
	h := newTmplHarness(t, &tmplConf{stored: models.TestSet{Template: tmpl}}, cs, nil)
	db := &lazyDB{prTestDB: prTestDB{cases: cs}}
	// The check's read (the first) fails; the run's would not.
	db.change = func(name string, n int, tc *models.TestCase) (*models.TestCase, error) {
		if name == "test-1" && n == 1 {
			return nil, fmt.Errorf("failed to read test case: %w", &fs.PathError{Op: "read", Path: "test-1.yaml", Err: syscall.EIO})
		}
		return tc, nil
	}
	useLazyDB(h.r, db)
	h.run(t)
	res := resultsOf(h.report.results)
	r := res["test-1"]
	if r.Status != models.TestStatusFailed || !hasCategory(r, models.TestCaseRefused) ||
		len(r.TemplateFailures) != 1 || !strings.Contains(r.TemplateFailures[0].Why, "input/output error") {
		t.Fatalf("test-1: %s %+v; want FAILED unsent, TEST_CASE_REFUSED with the read's error", r.Status, r.TemplateFailures)
	}
	if got := app.sent("POST", "/login"); len(got) != 0 {
		t.Errorf("test-1, which the check never read, was sent %d times", len(got))
	}
	if res["test-2"].Status != models.TestStatusPassed {
		t.Errorf("test-2 %s; want PASSED", res["test-2"].Status)
	}
}

// The run's last test case is sent from the read lastSentOf made of it: its
// file is read once per pass, and a change to the file after that read
// changes nothing: it is sent, and carries KEPLOY-LAST-TESTCASE.
func TestRunTestSetLazyLastTestIsSentFromItsOneRead(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", streamed), func(t *testing.T) {
			h := newPartialRunHarness(t, 4, 0)
			if streamed {
				h.streaming("test-3", "test-4")
			}
			h.replayer.noLaterSetRuns = true
			var last []string
			h.replayer.hookImpl = caseChangingHooks{sentLast: &last}
			db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
			// Gone after its first read: lastSentOf's.
			db.change = func(name string, n int, tc *models.TestCase) (*models.TestCase, error) {
				if name == "test-4" && n > 1 {
					return nil, fmt.Errorf("open test-4.yaml: %w", fs.ErrNotExist)
				}
				return tc, nil
			}
			useLazyDB(h.replayer, db)
			if status := h.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("the set ended %s; want PASSED", status)
			}
			if !reflect.DeepEqual(last, []string{"test-4"}) {
				t.Fatalf("sent as the run's last: %v; want [test-4]", last)
			}
			if n := db.loads["test-4"]; n != 1 {
				t.Errorf("test-4's file was read %d times; want once", n)
			}
		})
	}
}

// A test case whose bodies are not those the template check judged is not
// sent: an untemplated one that holds template text now, a templated one
// whose bodies changed. One whose file is as it was is sent.
func TestRunTestSetLazyBodiesChangedAfterTheCheckFailUnsent(t *testing.T) {
	t.Run("an untemplated test case given template text", func(t *testing.T) {
		h := newPartialRunHarness(t, 3, 0)
		var sent []string
		h.replayer.hookImpl = caseChangingHooks{sent: &sent}
		db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
		db.change = func(name string, _ int, tc *models.TestCase) (*models.TestCase, error) {
			if name == "test-2" {
				tc.HTTPReq.Body = `{"id":"{{string .id}}"}`
			}
			return tc, nil
		}
		useLazyDB(h.replayer, db)
		h.run(t)
		assertFailedUnsentChanged(t, resultsOf(h.report.results)["test-2"])
		if slices.Contains(sent, "test-2") {
			t.Errorf("test-2 was sent with template text the check never saw")
		}
		if !reflect.DeepEqual(sent, []string{"test-1", "test-3"}) {
			t.Errorf("sent %v; want [test-1 test-3]", sent)
		}
	})
	for _, changed := range []bool{true, false} {
		name := "a templated test case as it was"
		if changed {
			name = "a templated test case whose body changed"
		}
		t.Run(name, func(t *testing.T) {
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					writeJSON(w, http.StatusOK, `{"token":"T1live0001"}`)
				})
			})
			tmpl := map[string]interface{}{"token": "T0rec00001"}
			cs := []*models.TestCase{
				tmplCase(1, app.addr, "POST", "/login", map[string]string{"Content-Type": "application/json"}, `{"user":"alice"}`,
					recorded(200, nil, `{"token":"{{capture string .token}}"}`, tmpl)),
			}
			h := newTmplHarness(t, &tmplConf{stored: models.TestSet{Template: tmpl}}, cs, nil)
			db := &lazyDB{prTestDB: prTestDB{cases: cs}}
			// The check reads it first; the run second.
			db.change = func(_ string, n int, tc *models.TestCase) (*models.TestCase, error) {
				if changed && n > 1 {
					tc.HTTPReq.Body = `{"user":"{{string .token}}"}`
				}
				return tc, nil
			}
			useLazyDB(h.r, db)
			h.run(t)
			r := resultsOf(h.report.results)["test-1"]
			if !changed {
				if r.Status != models.TestStatusPassed {
					t.Fatalf("test-1 %s %+v; want PASSED: its file is as the check read it", r.Status, r.TemplateFailures)
				}
				return
			}
			assertFailedUnsentChanged(t, r)
			if got := app.sent("POST", "/login"); len(got) != 0 {
				t.Errorf("test-1 was sent %d times with bodies the check did not judge", len(got))
			}
		})
	}
}

func assertFailedUnsentChanged(t *testing.T, r models.TestResult) {
	t.Helper()
	if r.Status != models.TestStatusFailed || !hasCategory(r, models.TestCaseRefused) ||
		len(r.TemplateFailures) != 1 || !strings.Contains(r.TemplateFailures[0].Why, errBodiesChanged.Error()) {
		t.Fatalf("%s: %s %+v; want FAILED unsent, TEST_CASE_REFUSED saying %q", r.TestCaseID, r.Status, r.TemplateFailures, errBodiesChanged)
	}
}

// A test case whose file changed after the set loaded in any field the index
// holds, its recorded times kept, fails unsent: a set read whole sends what
// it judged. One whose file is as it was is sent.
func TestRunTestSetLazyIndexFieldsChangedAfterLoadFailUnsent(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(tc *models.TestCase)
	}{
		{"its URL given a placeholder", func(tc *models.TestCase) { tc.HTTPReq.URL += "/{{string .orderId}}" }},
		{"its method", func(tc *models.TestCase) { tc.HTTPReq.Method = "DELETE" }},
		{"its status", func(tc *models.TestCase) { tc.HTTPResp.StatusCode = 201 }},
		{"a header", func(tc *models.TestCase) {
			tc.HTTPReq.Header = map[string]string{"Authorization": "Bearer {{string .token}}"}
		}},
		{"its noise", func(tc *models.TestCase) { tc.Noise = map[string][]string{"body.id": {}} }},
		{"nothing", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newPartialRunHarness(t, 3, 0)
			var sent []string
			h.replayer.hookImpl = caseChangingHooks{sent: &sent}
			db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
			db.change = func(name string, _ int, tc *models.TestCase) (*models.TestCase, error) {
				if name == "test-2" && c.change != nil {
					c.change(tc)
				}
				return tc, nil
			}
			useLazyDB(h.replayer, db)
			h.run(t)
			r := resultsOf(h.report.results)["test-2"]
			if c.change == nil {
				if r.Status != models.TestStatusPassed || !slices.Contains(sent, "test-2") {
					t.Fatalf("test-2 %s (sent %v); want PASSED, sent: its file is as the set loaded it", r.Status, sent)
				}
				return
			}
			if r.Status != models.TestStatusFailed || !hasCategory(r, models.TestCaseRefused) ||
				len(r.TemplateFailures) != 1 || !strings.Contains(r.TemplateFailures[0].Why, errTestCaseChanged.Error()) {
				t.Fatalf("test-2: %s %+v; want FAILED unsent, TEST_CASE_REFUSED saying %q", r.Status, r.TemplateFailures, errTestCaseChanged)
			}
			if slices.Contains(sent, "test-2") {
				t.Errorf("test-2 was sent with %s changed", c.name)
			}
		})
	}
}

// A test case whose file keploy cannot read (too many open files, a
// permission) fails as a read error, not as a change: the log and the
// reason say keploy could not read it, and never ask the user to stop
// editing a file nobody edited. A file gone is a change.
func TestRunTestSetLazyReadErrorIsNotAChange(t *testing.T) {
	h := newPartialRunHarness(t, 3, 0)
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
	db.change = func(name string, _ int, tc *models.TestCase) (*models.TestCase, error) {
		switch name {
		case "test-2":
			return nil, fmt.Errorf("failed to read test case %q: %w", name, &fs.PathError{Op: "open", Path: "test-2.yaml", Err: syscall.EMFILE})
		case "test-3":
			return nil, fmt.Errorf("failed to read test case %q: %w", name, &fs.PathError{Op: "open", Path: "test-3.yaml", Err: fs.ErrNotExist})
		}
		return tc, nil
	}
	useLazyDB(h.replayer, db)
	h.run(t)
	res := resultsOf(h.report.results)
	if why := res["test-2"].TemplateFailures; len(why) != 1 || !strings.Contains(why[0].Why, errTestCaseUnread.Error()) || strings.Contains(why[0].Why, errTestCaseChanged.Error()) {
		t.Errorf("test-2, its file unreadable: %+v; want the read error, not a change", why)
	}
	if why := res["test-3"].TemplateFailures; len(why) != 1 || !strings.Contains(why[0].Why, errTestCaseChanged.Error()) {
		t.Errorf("test-3, its file gone: %+v; want a change", why)
	}
	if n := logs.FilterMessage("failed the test without sending it: keploy could not read its file").Len(); n != 1 {
		t.Errorf("logged the read error %d times; want once", n)
	}
	if n := logs.FilterMessage("failed the test without sending it: its file changed after the test set loaded").Len(); n != 1 {
		t.Errorf("logged a change %d times; want once (test-3's)", n)
	}
}

// filteringTestDB is a TestDB that wraps the yaml test store by embedding it
// and changes what GetTestCases gives, as a program that embeds the replayer
// may (a test it must not replay left out): the store's index is promoted
// through the embedding.
type filteringTestDB struct {
	*testdb.TestYaml
	leaveOut string
}

func (d *filteringTestDB) GetTestCases(ctx context.Context, set string) ([]*models.TestCase, error) {
	all, err := d.TestYaml.GetTestCases(ctx, set)
	return slices.DeleteFunc(all, func(tc *models.TestCase) bool { return tc.Name == d.leaveOut }), err
}

// A TestDB that embeds the yaml store and overrides GetTestCases keeps its
// override: the index the embedding promotes is never taken from the TestDB,
// only from a caller that hands one over (LazyRun.Index).
func TestRunTestSetLazyNeverTakesAnIndexFromTheTestDB(t *testing.T) {
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })

	h := newPartialRunHarness(t, 3, 0)
	store := testdb.New(prLogger(), t.TempDir())
	for _, tc := range h.cases {
		if err := store.InsertTestCase(context.Background(), tc, "test-set-0", false); err != nil {
			t.Fatal(err)
		}
	}
	db := &filteringTestDB{TestYaml: store, leaveOut: "test-2"}
	if _, promoted := any(db).(TestCaseIndexer); !promoted {
		t.Fatal("the wrapper does not have the embedded store's index: the test would prove nothing")
	}
	// As a program that embeds the replayer builds it.
	r := NewReplayer(prLogger(), db, h.replayer.mockDB, h.replayer.reportDB, h.replayer.mappingDB, h.replayer.testSetConf,
		h.replayer.telemetry, h.replayer.instrumentation, nil, h.replayer.config).(*Replayer)
	if r.indexer() != nil {
		t.Fatal("a replayer built with a TestDB that can index reads its sets lazily without being asked to")
	}
	h.replayer.testDB = db
	h.run(t)
	res := resultsOf(h.report.results)
	if _, ran := res["test-2"]; ran {
		t.Errorf("test-2, which the TestDB's GetTestCases leaves out, was run: %+v", res["test-2"])
	}
	if len(res) != 2 {
		t.Errorf("results for %v; want test-1 and test-3", slices.Sorted(maps.Keys(res)))
	}
}

// SetTestHooks and SetReportDB turn the result spill off: the caller that
// asked for it vouched for the hooks and the ReportDB it had then.
func TestSetLazyRunSpillOffWithOtherHooksOrReportDB(t *testing.T) {
	r := &Replayer{}
	r.SetLazyRun(LazyRun{SpillResultBodies: true})
	r.SetTestHooks(prHooks{})
	if r.lazyRun.SpillResultBodies {
		t.Error("the spill stayed on with other hooks")
	}
	r.SetLazyRun(LazyRun{SpillResultBodies: true})
	r.SetReportDB(&prReportDB{})
	if r.lazyRun.SpillResultBodies {
		t.Error("the spill stayed on with another ReportDB")
	}
}

// A last test case lastSentOf could not read (a passing error: too many
// open files) fails unsent even though a later read would succeed: the test
// before it carries KEPLOY-LAST-TESTCASE and is the last request sent, so
// the run is not finalized before a request that goes after it.
func TestRunTestSetLazyLastTestUnreadOnceIsNotSentAfterTheLast(t *testing.T) {
	h := newPartialRunHarness(t, 5, 0)
	h.replayer.noLaterSetRuns = true
	var last, sent []string
	h.replayer.hookImpl = caseChangingHooks{sentLast: &last, sent: &sent}
	db := &lazyDB{prTestDB: prTestDB{cases: h.cases}}
	db.change = func(name string, n int, tc *models.TestCase) (*models.TestCase, error) {
		if name == "test-5" && n == 1 {
			return nil, fmt.Errorf("failed to read test case %q: %w", name, &fs.PathError{Op: "open", Path: "test-5.yaml", Err: syscall.EMFILE})
		}
		return tc, nil
	}
	useLazyDB(h.replayer, db)
	h.run(t)
	if !reflect.DeepEqual(last, []string{"test-4"}) {
		t.Fatalf("sent as the run's last: %v; want [test-4]", last)
	}
	if len(sent) == 0 || sent[len(sent)-1] != "test-4" || slices.Contains(sent, "test-5") {
		t.Fatalf("sent %v; want test-4 last and test-5 never", sent)
	}
	r := resultsOf(h.report.results)["test-5"]
	if r.Status != models.TestStatusFailed || len(r.TemplateFailures) != 1 || !strings.Contains(r.TemplateFailures[0].Why, errTestCaseUnread.Error()) {
		t.Errorf("test-5: %s %+v; want FAILED unsent with the read error", r.Status, r.TemplateFailures)
	}
}

// A test case the template check refused whose file then changed fails with
// its refusal, as a set read whole fails it, not as a changed file.
func TestRunTestSetLazyRefusedTestWhoseFileChangedKeepsItsRefusal(t *testing.T) {
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			writeJSON(w, http.StatusOK, `{"token":"T1live0001"}`)
		})
	})
	tmpl := map[string]interface{}{"token": "T0rec00001"}
	cs := []*models.TestCase{
		// A capture with no type is refused when the set loads.
		tmplCase(1, app.addr, "POST", "/login", map[string]string{"Content-Type": "application/json"}, `{"user":"alice"}`,
			recorded(200, nil, `{"token":"{{capture .token}}"}`, tmpl)),
	}
	h := newTmplHarness(t, &tmplConf{stored: models.TestSet{Template: tmpl}}, cs, nil)
	db := &lazyDB{prTestDB: prTestDB{cases: cs}}
	// The check reads it (first read); then its file changes.
	db.change = func(_ string, n int, tc *models.TestCase) (*models.TestCase, error) {
		if n > 1 {
			tc.HTTPReq.Timestamp = tc.HTTPReq.Timestamp.Add(time.Hour)
		}
		return tc, nil
	}
	useLazyDB(h.r, db)
	h.run(t)
	r := resultsOf(h.report.results)["test-1"]
	if r.Status != models.TestStatusFailed || !hasCategory(r, models.TemplateVariable) || hasCategory(r, models.TestCaseRefused) {
		t.Fatalf("test-1: %s %+v; want FAILED as TEMPLATE_VARIABLE, its refusal, not a changed file", r.Status, r.TemplateFailures)
	}
	for _, f := range r.TemplateFailures {
		if strings.Contains(f.Why, errTestCaseChanged.Error()) {
			t.Errorf("test-1's reason names a changed file: %q", f.Why)
		}
	}
	if got := app.sent("POST", "/login"); len(got) != 0 {
		t.Errorf("the refused test case was sent %d times", len(got))
	}
}
