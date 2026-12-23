package replay

import (
	"context"
	"strings"
	"testing"

	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type memF2dPayloadSource struct {
	byName map[string]*models.Mock
}

func (s memF2dPayloadSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	return s.byName[at.Name], nil
}
func (memF2dPayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (memF2dPayloadSource) PayloadMutator() models.PayloadMutator   { return nil }

func makeF2dHTTPGetMock(name, url, respBody string, status int) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    url,
				Header: map[string]string{"Host": "127.0.0.1:19102"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
		},
	}
}

func makeF2dHTTPPostMock(name, url, reqBody, respBody string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    url,
				Header: map[string]string{"Host": "127.0.0.1:19102"},
				Body:   reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
		},
	}
}

func TestF2d_IdenticalReadOnlyHTTPRedundantCallExcusedWithNotice(t *testing.T) {
	m1 := makeF2dHTTPGetMock("mock-2", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200)
	m2 := makeF2dHTTPGetMock("mock-3", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200)
	roKeys := make(map[string]f2dMockKey)
	indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{m1, m2})

	excused, allExcused, notices := evaluateFewerIdenticalReads(
		"get-double-read-1",
		[]string{"mock-2", "mock-3"},
		[]string{"mock-2"},
		roKeys,
		nil,
	)
	if !allExcused {
		t.Fatalf("expected 1-of-2 identical HTTP GET read to be excused, got allExcused=false")
	}
	if !excused["mock-3"] || len(excused) != 1 {
		t.Fatalf("excused = %v, want {mock-3:true}", excused)
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %+v, want 1 notice", notices)
	}
	n := notices[0]
	if n.TestCase != "get-double-read-1" || n.ActualCount != 1 || n.RecordedCount != 2 {
		t.Fatalf("unexpected notice counts: %+v", n)
	}
	if len(n.UnusedMocks) != 1 || n.UnusedMocks[0] != "mock-3" {
		t.Fatalf("unexpected unused mocks: %+v", n.UnusedMocks)
	}
	if !strings.Contains(n.Call, "/item/42") {
		t.Fatalf("notice call %q must name the call", n.Call)
	}
	warn := formatFewerIdenticalReadWarning(n)
	if !strings.Contains(warn, "get-double-read-1") || !strings.Contains(warn, "1/2") || !strings.Contains(warn, "/item/42") || !strings.Contains(warn, "mock-3") {
		t.Fatalf("warning %q missing required fields", warn)
	}

	// clearExcusedDepAssertion clears missing row while preserving Checked/Consumed.
	dep := depAssertion{
		Checked:  true,
		Consumed: 1,
		Rows:     []models.DepResult{{Name: "deps[1]"}},
		LogNames: []string{"deps[1]"},
		Missing:  []models.UnconsumedMock{{Name: "mock-3", Kind: string(models.HTTP)}},
	}
	cleared := clearExcusedDepAssertion(dep, excused)
	if !cleared.Checked || cleared.Consumed != 1 || len(cleared.Rows) != 0 || len(cleared.Missing) != 0 {
		t.Fatalf("clearExcusedDepAssertion = %+v, want Checked=true Consumed=1 empty Rows/Missing", cleared)
	}
}

func TestF2d_FailClosedControls(t *testing.T) {
	t.Run("zero_of_one_read_fails_closed", func(t *testing.T) {
		m1 := makeF2dHTTPGetMock("mock-1", "http://127.0.0.1:19102/item/42", `{"id":42}`, 200)
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{m1})
		_, allExcused, notices := evaluateFewerIdenticalReads("tc-1", []string{"mock-1"}, nil, roKeys, nil)
		if allExcused || len(notices) != 0 {
			t.Fatalf("0-of-1 read must fail closed, got allExcused=%v notices=%+v", allExcused, notices)
		}
	})

	t.Run("zero_of_two_reads_fails_closed", func(t *testing.T) {
		m1 := makeF2dHTTPGetMock("mock-1", "http://127.0.0.1:19102/item/42", `{"id":42}`, 200)
		m2 := makeF2dHTTPGetMock("mock-2", "http://127.0.0.1:19102/item/42", `{"id":42}`, 200)
		other := makeF2dHTTPGetMock("mock-other", "http://127.0.0.1:19102/other", `{"ok":true}`, 200)
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{m1, m2, other})
		_, allExcused, _ := evaluateFewerIdenticalReads("tc-1", []string{"mock-1", "mock-2", "mock-other"}, []string{"mock-other"}, roKeys, nil)
		if allExcused {
			t.Fatal("0-of-2 reads of /item/42 must fail closed even when /other was consumed")
		}
	})

	t.Run("one_of_two_identical_writes_fails_closed", func(t *testing.T) {
		w1 := makeF2dHTTPPostMock("w-1", "http://127.0.0.1:19102/orders", `{"n":1}`, `{"ok":true}`)
		w2 := makeF2dHTTPPostMock("w-2", "http://127.0.0.1:19102/orders", `{"n":1}`, `{"ok":true}`)
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{w1, w2})
		_, allExcused, _ := evaluateFewerIdenticalReads("tc-write", []string{"w-1", "w-2"}, []string{"w-1"}, roKeys, nil)
		if allExcused {
			t.Fatal("1-of-2 identical POST writes must fail closed")
		}
	})

	t.Run("same_request_different_answer_fails_closed", func(t *testing.T) {
		// e.g. retry on 503 -> 200, or two GETs returning different versions v=1 vs v=2
		r1 := makeF2dHTTPGetMock("r-1", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200)
		r2 := makeF2dHTTPGetMock("r-2", "http://127.0.0.1:19102/item/42", `{"id":42,"v":2}`, 200)
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{r1, r2})
		_, allExcused, _ := evaluateFewerIdenticalReads("tc-diff-ans", []string{"r-1", "r-2"}, []string{"r-1"}, roKeys, nil)
		if allExcused {
			t.Fatal("identical GET request with different answer must fail closed")
		}
	})

	t.Run("get_with_body_or_upgrade_fails_closed", func(t *testing.T) {
		b1 := makeF2dHTTPGetMock("b-1", "http://127.0.0.1:19102/search", `{"hits":1}`, 200)
		b1.Spec.HTTPReq.Body = `{"q":"a"}`
		b2 := makeF2dHTTPGetMock("b-2", "http://127.0.0.1:19102/search", `{"hits":1}`, 200)
		b2.Spec.HTTPReq.Body = `{"q":"a"}`
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{b1, b2})
		if len(roKeys) != 0 {
			t.Fatalf("GET with body must not enter roKeys, got %+v", roKeys)
		}
		_, allExcused, _ := evaluateFewerIdenticalReads("tc-body", []string{"b-1", "b-2"}, []string{"b-1"}, roKeys, nil)
		if allExcused {
			t.Fatal("1-of-2 HTTP GET with request body must fail closed")
		}

		u1 := makeF2dHTTPGetMock("u-1", "http://127.0.0.1:19102/ws", ``, 200)
		u1.Spec.HTTPReq.Header["Upgrade"] = "websocket"
		u2 := makeF2dHTTPGetMock("u-2", "http://127.0.0.1:19102/ws", ``, 200)
		u2.Spec.HTTPReq.Header["Upgrade"] = "websocket"
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{u1, u2})
		if len(roKeys) != 0 {
			t.Fatalf("GET with Upgrade must not enter roKeys, got %+v", roKeys)
		}
	})

	t.Run("mixed_redundant_read_and_missing_write_fails_closed", func(t *testing.T) {
		r1 := makeF2dHTTPGetMock("r-1", "http://127.0.0.1:19102/item/42", `{"id":42}`, 200)
		r2 := makeF2dHTTPGetMock("r-2", "http://127.0.0.1:19102/item/42", `{"id":42}`, 200)
		w1 := makeF2dHTTPPostMock("w-1", "http://127.0.0.1:19102/audit", `{"x":1}`, `{"ok":true}`)
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{r1, r2, w1})
		_, allExcused, notices := evaluateFewerIdenticalReads("tc-mix", []string{"r-1", "r-2", "w-1"}, []string{"r-1"}, roKeys, nil)
		if allExcused || len(notices) != 0 {
			t.Fatalf("test missing both redundant read and unmade write must fail closed, got allExcused=%v notices=%+v", allExcused, notices)
		}
	})

	t.Run("mysql_select_ok_vs_for_update_and_user_fn_fail_closed", func(t *testing.T) {
		eof := &mysql.GenericResponse{Data: []byte{0x05, 0x00, 0x00, 0x01, 0xFE, 0x00, 0x00, 0x02, 0x00}}
		mkMySQL := func(name, sql string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata:       map[string]string{"destPort": "3306", "database": "app"},
					MySQLRequests:  []mysql.Request{{Message: &mysql.QueryPacket{Query: sql}}},
					MySQLResponses: []mysql.Response{{Message: &mysql.TextResultSet{FinalResponse: eof}}},
				},
			}
		}
		s1 := mkMySQL("sql-1", "SELECT val FROM items WHERE id = 42")
		s2 := mkMySQL("sql-2", "SELECT val FROM items WHERE id = 42")
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{s1, s2})
		_, allExcused, notices := evaluateFewerIdenticalReads("tc-mysql", []string{"sql-1", "sql-2"}, []string{"sql-1"}, roKeys, nil)
		if !allExcused || len(notices) != 1 {
			t.Fatalf("1-of-2 identical MySQL SELECT should be excused, got allExcused=%v notices=%+v", allExcused, notices)
		}

		// FOR UPDATE and user function must NEVER enter roKeys.
		lock1 := mkMySQL("lock-1", "SELECT val FROM items WHERE id = 42 FOR UPDATE")
		lock2 := mkMySQL("lock-2", "SELECT val FROM items WHERE id = 42 FOR UPDATE")
		fn1 := mkMySQL("fn-1", "SELECT my_user_fn(id) FROM items WHERE id = 42")
		fn2 := mkMySQL("fn-2", "SELECT my_user_fn(id) FROM items WHERE id = 42")
		roBad := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roBad, []*models.Mock{lock1, lock2, fn1, fn2})
		if len(roBad) != 0 {
			t.Fatalf("FOR UPDATE / user_fn SQL mocks must not enter roKeys, got %+v", roBad)
		}
	})

	t.Run("unregistered_kind_fails_closed", func(t *testing.T) {
		// REDIS has no ConcurrentKeys registered here -> must fail closed even though IsReadOnlyDataMock is true.
		mkRedis := func(name string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.REDIS,
				Spec: models.MockSpec{
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n"}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "$3\r\nbar\r\n"}}}},
				},
			}
		}
		roKeys := make(map[string]f2dMockKey)
		indexReadOnlyIdenticalKeys(roKeys, []*models.Mock{mkRedis("r1"), mkRedis("r2")})
		_, allExcused, _ := evaluateFewerIdenticalReads("tc-redis", []string{"r1", "r2"}, []string{"r1"}, roKeys, nil)
		if allExcused {
			t.Fatal("kind without registered ConcurrentKeys must fail closed")
		}
	})

	t.Run("on_disk_indexed_mocks_hydrate_on_demand", func(t *testing.T) {
		full1 := makeF2dHTTPGetMock("disk-1", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200)
		full2 := makeF2dHTTPGetMock("disk-2", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200)
		src := memF2dPayloadSource{byName: map[string]*models.Mock{
			"disk-1": makeF2dHTTPGetMock("disk-1", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200),
			"disk-2": makeF2dHTTPGetMock("disk-2", "http://127.0.0.1:19102/item/42", `{"id":42,"v":1}`, 200),
		}}
		full1.LeavePayloadOnDisk(src, models.PayloadAt{Name: "disk-1"})
		full2.LeavePayloadOnDisk(src, models.PayloadAt{Name: "disk-2"})
		refs := map[string]*models.Mock{"disk-1": full1, "disk-2": full2}
		roKeys := make(map[string]f2dMockKey)
		rejected := make(map[string]bool)
		resolveReadOnlyIdenticalKeysOnDemand(context.Background(), []string{"disk-1", "disk-2"}, []string{"disk-1"}, refs, roKeys, rejected)
		if len(refs) != 0 {
			t.Fatalf("resolved on-disk refs should be dropped from refs map, got %d remaining", len(refs))
		}
		_, allExcused, notices := evaluateFewerIdenticalReads("tc-disk", []string{"disk-1", "disk-2"}, []string{"disk-1"}, roKeys, nil)
		if !allExcused || len(notices) != 1 || notices[0].ActualCount != 1 || notices[0].RecordedCount != 2 {
			t.Fatalf("on-disk indexed 1-of-2 identical HTTP GET should be excused, got allExcused=%v notices=%+v", allExcused, notices)
		}
	})

	t.Run("flatten_skips_failed_or_capture_lost_tests", func(t *testing.T) {
		byTest := map[string][]models.FewerIdenticalReadNotice{
			"tc-pass": {{TestCase: "tc-pass", Protocol: "HTTP", Call: "GET /a", RecordedCount: 2, ActualCount: 1}},
			"tc-fail": {{TestCase: "tc-fail", Protocol: "HTTP", Call: "GET /b", RecordedCount: 2, ActualCount: 1}},
			"tc-drop": {{TestCase: "tc-drop", Protocol: "HTTP", Call: "GET /c", RecordedCount: 2, ActualCount: 1}},
		}
		results := []models.TestResult{
			{TestCaseID: "tc-pass", Status: models.TestStatusPassed},
			{TestCaseID: "tc-fail", Status: models.TestStatusFailed},
		}
		got := flattenFewerIdenticalReadNotices(byTest, results)
		if len(got) != 1 || got[0].TestCase != "tc-pass" {
			t.Fatalf("expected only tc-pass notice, got %+v", got)
		}
	})
}
