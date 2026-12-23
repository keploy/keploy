package http

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type dynamicHTTPKnownDb struct {
	*mockMemDb
	recorded map[string]bool
	known    map[string]bool
}

func (d *dynamicHTTPKnownDb) DynamicValKnownValue(v string) bool {
	return d.known[strings.ToLower(strings.TrimSpace(v))]
}

func (d *dynamicHTTPKnownDb) DynamicValRecordedValue(v string) bool {
	return d.recorded[strings.ToLower(strings.TrimSpace(v))]
}

func dynamicHTTPReq(t *testing.T, method, rawURL, body string) *req {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	hdr := http.Header{}
	if u.Host != "" {
		hdr.Set("Host", u.Host)
	}
	if body != "" {
		hdr.Set("Content-Type", "application/json")
	}
	return &req{
		method: method,
		url:    u,
		header: hdr,
		body:   []byte(body),
		raw:    []byte(body),
	}
}

func TestDynamicHTTP_EchoesAndAllowlist(t *testing.T) {
	const (
		recID  = "550e8400-e29b-41d4-a716-446655440000"
		liveID = "661f9511-f3ac-42e5-b827-557766551111"
	)
	now := time.Now().UTC()

	t.Run("body_uuid_echoed_in_response_without_learned_entry", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		h := newHTTP()
		h.Logger = zap.New(core)
		rec := &models.Mock{
			Name: "pay-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: now.Add(-10 * time.Second),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://payments.local/pay",
					Header: map[string]string{
						"Host":         "payments.local",
						"Content-Type": "application/json",
					},
					Body: `{"amount":10,"requestId":"` + recID + `"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type": "application/json",
						"X-Echo-Id":    recID,
					},
					Body: `{"status":"ok","echoedId":"` + recID + `"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		live := dynamicHTTPReq(t, "POST", "http://payments.local/pay", `{"amount":10,"requestId":"`+liveID+`"}`)

		ok, stub, _, err := h.match(context.Background(), live, db, nil, nil, nil, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("expected dynamic echo match: ok=%v stub=%v err=%v", ok, stub, err)
		}
		if !strings.Contains(stub.Spec.HTTPResp.Body, liveID) || strings.Contains(stub.Spec.HTTPResp.Body, recID) {
			t.Fatalf("served body must echo live UUID %q, got %q", liveID, stub.Spec.HTTPResp.Body)
		}
		if got := stub.Spec.HTTPResp.Header["X-Echo-Id"]; got != liveID {
			t.Fatalf("served header X-Echo-Id = %q, want %q", got, liveID)
		}
		// Original pooled mock must remain untouched.
		if !strings.Contains(rec.Spec.HTTPResp.Body, recID) || rec.Spec.HTTPResp.Header["X-Echo-Id"] != recID {
			t.Fatalf("pooled mock was mutated: body=%q hdr=%v", rec.Spec.HTTPResp.Body, rec.Spec.HTTPResp.Header)
		}
		if notices := logs.FilterMessage("matched HTTP mock via dynamic per-run values").All(); len(notices) != 1 {
			t.Fatalf("expected 1 INFO notice, got %d", len(notices))
		}
	})

	t.Run("compound_business_change_refused", func(t *testing.T) {
		h := newHTTP()
		rec := &models.Mock{
			Name: "pay-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: now,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://payments.local/pay",
					Header: map[string]string{"Host": "payments.local", "Content-Type": "application/json"},
					Body:   `{"amount":10,"requestId":"` + recID + `"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		live := dynamicHTTPReq(t, "POST", "http://payments.local/pay", `{"amount":12,"requestId":"`+liveID+`"}`)

		ok, stub, _, err := h.match(context.Background(), live, db, nil, nil, nil, false)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok || stub != nil {
			t.Fatalf("compound change (amount 10->12 + new UUID) must be refused, got ok=%v stub=%v", ok, stub)
		}
	})

	t.Run("path_query_array_and_timestamp_dynamic_match", func(t *testing.T) {
		h := newHTTP()
		recTS := now.Add(-30 * time.Second).Format(time.RFC3339)
		liveTS := now.Add(-1 * time.Second).Format(time.RFC3339)
		rec := &models.Mock{
			Name: "order-dyn-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: now.Add(-30 * time.Second),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://orders.local/v1/orders/" + recID + "?trace=507f1f77bcf86cd799439011",
					Header: map[string]string{
						"Host":         "orders.local",
						"Content-Type": "application/json",
					},
					Body: `{"ts":"` + recTS + `","items":[{"id":"` + recID + `","sku":"BOOK-1"}]}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"order":"` + recID + `"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		live := dynamicHTTPReq(t, "POST",
			"http://orders.local/v1/orders/"+liveID+"?trace=65a1b2c3d4e5f60718293a4b",
			`{"ts":"`+liveTS+`","items":[{"id":"`+liveID+`","sku":"BOOK-1"}]}`)

		ok, stub, _, err := h.match(context.Background(), live, db, nil, nil, nil, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("expected path+query+array+timestamp dynamic match: ok=%v stub=%v err=%v", ok, stub, err)
		}
		if !strings.Contains(stub.Spec.HTTPResp.Body, liveID) {
			t.Fatalf("expected path/array UUID echoed in response, got %q", stub.Spec.HTTPResp.Body)
		}

		// Business field inside array changed ("BOOK-1" -> "BOOK-2") must fail.
		db2 := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		liveBad := dynamicHTTPReq(t, "POST",
			"http://orders.local/v1/orders/"+liveID+"?trace=65a1b2c3d4e5f60718293a4b",
			`{"ts":"`+liveTS+`","items":[{"id":"`+liveID+`","sku":"BOOK-2"}]}`)
		ok2, stub2, _, _ := h.match(context.Background(), liveBad, db2, nil, nil, nil, false)
		if ok2 || stub2 != nil {
			t.Fatalf("array business sku change must be refused, got ok=%v", ok2)
		}
	})
}

func TestDynamicHTTP_CredentialHeaders(t *testing.T) {
	makeMock := func(hdr map[string]string) *models.Mock {
		h := map[string]string{"Host": "api.local"}
		for k, v := range hdr {
			h[k] = v
		}
		return &models.Mock{
			Name: "auth-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.local/profile",
					Header: h,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"user":"ok"}`},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
	}
	makeReq := func(hdr map[string]string) *req {
		r := dynamicHTTPReq(t, "GET", "http://api.local/profile", "")
		for k, v := range hdr {
			r.header.Set(k, v)
		}
		return r
	}

	cases := []struct {
		name      string
		recHdr    map[string]string
		liveHdr   map[string]string
		wantMatch bool
	}{
		{
			name:      "rotated_bearer_matches",
			recHdr:    map[string]string{"Authorization": "Bearer rec-oauth-token-111"},
			liveHdr:   map[string]string{"Authorization": "Bearer live-oauth-token-222"},
			wantMatch: true,
		},
		{
			name:      "missing_authorization_on_live_refused",
			recHdr:    map[string]string{"Authorization": "Bearer rec-oauth-token-111"},
			liveHdr:   map[string]string{},
			wantMatch: false,
		},
		{
			name:      "scheme_change_bearer_to_basic_refused",
			recHdr:    map[string]string{"Authorization": "Bearer rec-oauth-token-111"},
			liveHdr:   map[string]string{"Authorization": "Basic YWxpY2U6c2VjcmV0"},
			wantMatch: false,
		},
		{
			name:      "basic_auth_same_user_rotated_password_matches",
			recHdr:    map[string]string{"Authorization": "Basic YWxpY2U6b2xkcGFzcw=="}, // alice:oldpass
			liveHdr:   map[string]string{"Authorization": "Basic YWxpY2U6bmV3cGFzcw=="}, // alice:newpass
			wantMatch: true,
		},
		{
			name:      "basic_auth_user_change_refused",
			recHdr:    map[string]string{"Authorization": "Basic YWxpY2U6c2VjcmV0"}, // alice:secret
			liveHdr:   map[string]string{"Authorization": "Basic Ym9iOnNlY3JldA=="}, // bob:secret
			wantMatch: false,
		},
		{
			name:      "non_allowlisted_x_amz_target_refused",
			recHdr:    map[string]string{"X-Amz-Target": "DynamoDB_20120810.PutItem"},
			liveHdr:   map[string]string{"X-Amz-Target": "DynamoDB_20120810.GetItem"},
			wantMatch: false,
		},
		{
			name:      "non_allowlisted_x_tenant_id_refused",
			recHdr:    map[string]string{"X-Tenant-Id": "tenant-acme-prod-0001"},
			liveHdr:   map[string]string{"X-Tenant-Id": "tenant-globex-prod-0002"},
			wantMatch: false,
		},
		{
			name:      "proxy_authorization_aws4_sigv4a_refused",
			recHdr:    map[string]string{"Proxy-Authorization": "AWS4-ECDSA-P256-SHA256 Credential=AKID/20261015/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=abcd"},
			liveHdr:   map[string]string{"Proxy-Authorization": "AWS4-ECDSA-P256-SHA256 Credential=AKID/20261015/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=ef01"},
			wantMatch: false,
		},
		{
			name:      "cookie_session_rotated_business_same_matches",
			recHdr:    map[string]string{"Cookie": "session_id=rec123; role=admin"},
			liveHdr:   map[string]string{"Cookie": "session_id=live999; role=admin"},
			wantMatch: true,
		},
		{
			name:      "cookie_business_state_changed_refused",
			recHdr:    map[string]string{"Cookie": "session_id=rec123; role=admin"},
			liveHdr:   map[string]string{"Cookie": "session_id=rec123; role=user"},
			wantMatch: false,
		},
		{
			name:      "x_api_key_rotated_matches",
			recHdr:    map[string]string{"X-Api-Key": "k_live_oldkey12345"},
			liveHdr:   map[string]string{"X-Api-Key": "k_live_newkey98765"},
			wantMatch: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHTTP()
			db := &mockMemDb{mocks: []*models.Mock{makeMock(tc.recHdr)}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			ok, stub, _, err := h.match(context.Background(), makeReq(tc.liveHdr), db, nil, nil, nil, false)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok != tc.wantMatch || (tc.wantMatch && stub == nil) {
				t.Fatalf("match = %v (stub=%v), want %v", ok, stub, tc.wantMatch)
			}
		})
	}
}

// Wrong-answer guard: two recordings that differ ONLY in a dynamic UUID must
// each serve their own recording when queried with their ID, must never
// cross-serve a known recorded ID, and must refuse an ambiguous new ID.
func TestDynamicHTTP_WrongAnswerGuardTwoRecordingsDifferOnlyInDynamicID(t *testing.T) {
	const (
		uuidA   = "550e8400-e29b-41d4-a716-446655440000"
		uuidB   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		uuidNew = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)
	makeCustomer := func(name, id, owner string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://crm.local/customers/" + id,
					Header: map[string]string{"Host": "crm.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"owner":"` + owner + `","id":"` + id + `"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
	}

	h := newHTTP()
	recA := makeCustomer("cust-a", uuidA, "Alice")
	recB := makeCustomer("cust-b", uuidB, "Bob")
	db := &mockMemDb{mocks: []*models.Mock{recA, recB}, updateUnFilteredReturn: true, deleteFilteredReturn: true}

	// 1. Live request for uuidB must receive Bob (never Alice).
	reqB := dynamicHTTPReq(t, "GET", "http://crm.local/customers/"+uuidB, "")
	ok, stub, _, err := h.match(context.Background(), reqB, db, nil, nil, nil, false)
	if err != nil || !ok || stub == nil || !strings.Contains(stub.Spec.HTTPResp.Body, `"Bob"`) {
		t.Fatalf("uuidB must match Bob, got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 2. Live request for uuidA must receive Alice.
	reqA := dynamicHTTPReq(t, "GET", "http://crm.local/customers/"+uuidA, "")
	ok, stub, _, err = h.match(context.Background(), reqA, db, nil, nil, nil, false)
	if err != nil || !ok || stub == nil || !strings.Contains(stub.Spec.HTTPResp.Body, `"Alice"`) {
		t.Fatalf("uuidA must match Alice, got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 3. Brand-new uuidNew when BOTH distinct recordings are unconsumed must
	//    refuse fail-closed (ambiguous: two distinct recordings fit).
	dbBoth := &mockMemDb{mocks: []*models.Mock{makeCustomer("cust-a", uuidA, "Alice"), makeCustomer("cust-b", uuidB, "Bob")}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	reqNew := dynamicHTTPReq(t, "GET", "http://crm.local/customers/"+uuidNew, "")
	ok, stub, _, err = h.match(context.Background(), reqNew, dbBoth, nil, nil, nil, false)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("ambiguous brand-new UUID matching two distinct recordings must be refused, got ok=%v stub=%v", ok, stub)
	}

	// 4. Known-value cross-mock guard: even if Customer B's mock was already
	//    spent, a live request carrying uuidB (present in the recorded set or
	//    inbound request) must NEVER match Customer A's recording.
	recAOnly := makeCustomer("cust-a", uuidA, "Alice")
	dbKnown := &dynamicHTTPKnownDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{recAOnly},
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		recorded: map[string]bool{strings.ToLower(uuidB): true},
		known:    map[string]bool{},
	}
	reqBForA := dynamicHTTPReq(t, "GET", "http://crm.local/customers/"+uuidB, "")
	ok, stub, _, err = h.match(context.Background(), reqBForA, dbKnown, nil, nil, nil, false)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("live request with Customer B's known UUID must never match Customer A, got ok=%v stub=%v", ok, stub)
	}

	// 5. Exact fixture/digest refusals: counting UUIDs, UUID v5, and
	//    40/64-char hex digests must stay strict misses.
	for _, tc := range []struct {
		name, recVal, liveVal string
	}{
		{"counting_uuid", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
		{"deterministic_uuid_v5", "a6edc906-2f9f-5fb2-a373-efac406f0ef2", "b7f2d118-3a0e-5cd1-9482-fabc517e1fa3"},
		{"git_sha_40_hex", "4539a186be225441c7d92501c2216713d1f08225", "cc0e2a8512fd3a67bdb12904f6251db1fc3992d4"},
		{"sha256_64_hex", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbExact := &mockMemDb{mocks: []*models.Mock{makeCustomer("rec-"+tc.name, tc.recVal, "Alice")}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			reqLive := dynamicHTTPReq(t, "GET", "http://crm.local/customers/"+tc.liveVal, "")
			ok, stub, _, err := h.match(context.Background(), reqLive, dbExact, nil, nil, nil, false)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok || stub != nil {
				t.Fatalf("%s must stay strict miss, got ok=%v stub=%v", tc.name, ok, stub)
			}
		})
	}
}

// TestDynamicHTTP_GiveUpFastPathAndLargeBodyRefusal verifies the give-up path
// of dynamicValServe on realistic inputs: a large JSON body with 65 arrays, a
// dynamic timestamp, and 1 changed business field must fail closed promptly
// without corrupting or mutating the recorded mock.
func TestDynamicHTTP_GiveUpFastPathAndLargeBodyRefusal(t *testing.T) {
	now := time.Now().UTC()
	var recB, liveB strings.Builder
	recB.WriteString(`{"ts":"` + now.Add(-15*time.Second).Format(time.RFC3339) + `","price":100,"groups":[`)
	liveB.WriteString(`{"ts":"` + now.Format(time.RFC3339) + `","price":101,"groups":[`)
	for i := 0; i < 65; i++ {
		if i > 0 {
			recB.WriteByte(',')
			liveB.WriteByte(',')
		}
		recB.WriteString(`[{"sku":"ITEM-A","qty":1}]`)
		liveB.WriteString(`[{"sku":"ITEM-A","qty":1}]`)
	}
	recB.WriteString(`]}`)
	liveB.WriteString(`]}`)

	rec := &models.Mock{
		Name: "large-body-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now.Add(-15 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://orders.local/bulk",
				Header: map[string]string{"Host": "orders.local", "Content-Type": "application/json"},
				Body:   recB.String(),
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	h := newHTTP()
	start := time.Now()
	ok, stub, diag, err := h.match(context.Background(), dynamicHTTPReq(t, "POST", "http://orders.local/bulk", liveB.String()), db, nil, nil, nil, false)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("large body with changed business price 100->101 must be refused, got ok=%v stub=%v", ok, stub)
	}
	if diag == nil || diag.closest == nil || diag.closest.Name != "large-body-1" {
		t.Fatalf("expected closest diag to point to large-body-1, got %+v", diag)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("large-body dynamic give-up took %v, want < 2s", elapsed)
	}
}

func TestDynamicHTTP_NilPoolEntryAndSinglePassEchoReplacer(t *testing.T) {
	const (
		recInner  = "550e8400-e29b-41d4-a716-446655440000"
		liveInner = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		recWrap   = "ord-" + recInner
		liveWrap  = "ord-" + liveInner
	)
	rec := &models.Mock{
		Name: "echo-wrap-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://orders.local/wrap/" + recWrap,
				Header: map[string]string{"Host": "orders.local", "Content-Type": "application/json"},
				Body:   `{"inner":"` + recInner + `","wrapped":"` + recWrap + `"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"X-Order": recWrap},
				Body:       `{"inner":"` + recInner + `","wrapped":"` + recWrap + `"}`,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	// Leading nil pool entry must not panic.
	db := &mockMemDb{mocks: []*models.Mock{nil, rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	live := dynamicHTTPReq(t, "POST", "http://orders.local/wrap/"+liveWrap, `{"inner":"`+liveInner+`","wrapped":"`+liveWrap+`"}`)
	ok, stub, _, err := newHTTP().match(context.Background(), live, db, nil, nil, nil, false)
	if err != nil || !ok || stub == nil {
		t.Fatalf("expected wrapped+inner echo match with leading nil pool entry, got ok=%v stub=%v err=%v", ok, stub, err)
	}
	wantBody := `{"inner":"` + liveInner + `","wrapped":"` + liveWrap + `"}`
	if stub.Spec.HTTPResp.Body != wantBody {
		t.Fatalf("echoed body = %q, want %q", stub.Spec.HTTPResp.Body, wantBody)
	}
	if got := stub.Spec.HTTPResp.Header["X-Order"]; got != liveWrap {
		t.Fatalf("echoed header X-Order = %q, want %q", got, liveWrap)
	}
}

// TestDynamicHTTP_OnlyMatchCascadeEnablesDynamicFallback is an AST caller
// inventory guard verifying that dynamicValServe is called from exactly one
// place (strictServeMode) and strictServeWithDynamic is called only from
// matchCascade (never from exactOnly or serveExactWorkerOnMovedRound).
func TestDynamicHTTP_OnlyMatchCascadeEnablesDynamicFallback(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var dynCallers, withDynCallers []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "dynamicValServe":
					dynCallers = append(dynCallers, fn.Name.Name)
				case "strictServeWithDynamic":
					withDynCallers = append(withDynCallers, fn.Name.Name)
				}
				return true
			})
		}
	}
	if !slices.Equal(dynCallers, []string{"strictServeMode"}) {
		t.Fatalf("dynamicValServe callers = %v, want [strictServeMode]", dynCallers)
	}
	if !slices.Equal(withDynCallers, []string{"matchCascade"}) {
		t.Fatalf("strictServeWithDynamic callers = %v, want [matchCascade]", withDynCallers)
	}
}

func TestDynamicHTTP_NoEchoForTimestampsAndCredentials(t *testing.T) {
	now := time.Now().UTC()
	recTS := now.Add(-20 * time.Second).Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)
	const (
		recTok  = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjE3MDAwMDAwMDB9.aaaaaaaaaaaaaaaaaaaaaaaaaaa"
		liveTok = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjE3MDAwMDAwMTB9.bbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	rec := &models.Mock{
		Name: "no-echo-ts-cred",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now.Add(-20 * time.Second),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://auth.local/check?ts=" + recTS,
				Header: map[string]string{"Host": "auth.local", "Content-Type": "application/json"},
				Body:   `{"access_token":"` + recTok + `"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"X-Recorded-At": recTS},
				Body:       `{"recordedAt":"` + recTS + `","auditTok":"` + recTok + `"}`,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	live := dynamicHTTPReq(t, "POST", "http://auth.local/check?ts="+liveTS, `{"access_token":"`+liveTok+`"}`)
	ok, stub, _, err := newHTTP().match(context.Background(), live, db, nil, nil, nil, false)
	if err != nil || !ok || stub == nil {
		t.Fatalf("expected dynamic match for timestamp+JWT, got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if stub.Spec.HTTPResp.Body != rec.Spec.HTTPResp.Body {
		t.Fatalf("timestamps and credentials must NOT be echoed into response body; got %q, want %q", stub.Spec.HTTPResp.Body, rec.Spec.HTTPResp.Body)
	}
	if stub.Spec.HTTPResp.Header["X-Recorded-At"] != recTS {
		t.Fatalf("timestamp must NOT be echoed into response header; got %q, want %q", stub.Spec.HTTPResp.Header["X-Recorded-At"], recTS)
	}
}

func TestDynamicHTTP_DuplicateReuseAndStatefulPollSequence(t *testing.T) {
	const (
		liveID1 = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		liveID2 = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)
	t.Run("per_test_reuse_identical_duplicates_served", func(t *testing.T) {
		makeDup := func(name string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://api.local/me",
						Header: map[string]string{"Host": "api.local", "Authorization": "Bearer rec-oauth-111"},
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, Consume: models.ConsumeReuse, IsFiltered: true},
			}
		}
		db := &mockMemDb{mocks: []*models.Mock{makeDup("me-1"), makeDup("me-2")}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		live := dynamicHTTPReq(t, "GET", "http://api.local/me", "")
		live.header.Set("Authorization", "Bearer live-oauth-222")
		ok, stub, _, err := newHTTP().match(context.Background(), live, db, nil, nil, nil, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("identical per-test ConsumeReuse duplicates with rotated Bearer must match, got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	t.Run("stateful_cursor_saturate_poll_sequence_advances", func(t *testing.T) {
		now := time.Now().UTC()
		makePoll := func(name string, ts time.Time, body string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://jobs.local/status/job-42",
						Header: map[string]string{"Host": "jobs.local", "Authorization": "Bearer rec-poll-token"},
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: body},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true, Consume: models.ConsumeCursorSaturate},
			}
		}
		db := &mockMemDb{
			mocks: []*models.Mock{
				makePoll("poll-1", now.Add(-2*time.Second), `{"id":"job-42","state":"pending"}`),
				makePoll("poll-2", now.Add(-1*time.Second), `{"id":"job-42","state":"done"}`),
			},
			updateUnFilteredReturn: true,
		}
		h := newHTTP()
		req1 := dynamicHTTPReq(t, "GET", "http://jobs.local/status/job-42", "")
		req1.header.Set("Authorization", "Bearer live-poll-token-"+liveID1)
		ok1, s1, _, err1 := h.match(context.Background(), req1, db, nil, nil, nil, true)
		if err1 != nil || !ok1 || s1 == nil || !strings.Contains(s1.Spec.HTTPResp.Body, `"pending"`) {
			t.Fatalf("first poll expected pending, got ok=%v stub=%v err=%v", ok1, s1, err1)
		}
		req2 := dynamicHTTPReq(t, "GET", "http://jobs.local/status/job-42", "")
		req2.header.Set("Authorization", "Bearer live-poll-token-"+liveID2)
		ok2, s2, _, err2 := h.match(context.Background(), req2, db, nil, nil, nil, true)
		if err2 != nil || !ok2 || s2 == nil || !strings.Contains(s2.Spec.HTTPResp.Body, `"done"`) {
			t.Fatalf("second poll expected done, got ok=%v stub=%v err=%v", ok2, s2, err2)
		}
	})
}

func TestDynamicHTTP_RecordsAbsentHeaderEvidenceAndPreservesDigestAndLineLengths(t *testing.T) {
	const (
		recID  = "550e8400-e29b-41d4-a716-446655440000"
		liveID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	)
	t.Run("records_absent_header_evidence_on_green_dynamic_serve", func(t *testing.T) {
		rec := &models.Mock{
			Name: "abs-dyn-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.local/orders/" + recID,
					Header: map[string]string{"Host": "api.local", "X-Agent-Prop": "prop-1"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + recID + `"}`},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		absDb := &absentNamesRecorderDb{
			mockMemDb: &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true},
			excused:   map[string]bool{"x-agent-prop": true},
		}
		ok, stub, _, err := newHTTP().match(context.Background(), dynamicHTTPReq(t, "GET", "http://api.local/orders/"+liveID, ""), absDb, nil, nil, nil, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("expected dynamic match with excused absent header, got ok=%v stub=%v err=%v", ok, stub, err)
		}
		if len(absDb.recordedNames) == 0 {
			t.Fatalf("expected RecordExcusedAbsentHeaderNames to record absent-header evidence on green dynamic serve")
		}
	})

	t.Run("trims_metadata_body_digests_and_updates_multiline_header_lengths", func(t *testing.T) {
		recShort := "ord-41d6a0c2e95b7f13"
		liveLong := "ord-5c9e2b7d1f04a368aabb"
		line1 := "a=" + recShort + "; Path=/"
		line2 := "b=static; Path=/"
		rec := &models.Mock{
			Name: "echo-meta-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.MetadataBodyDigestsKey: "etag=md5;content-md5=md5",
				},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.local/orders/" + recShort,
					Header: map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"ETag":       `"` + recShort + `"`,
						"Set-Cookie": line1 + "," + line2,
					},
					HeaderLineLengths: models.HeaderLineLengths{
						"Set-Cookie": {len(line1), len(line2)},
					},
					Body: `{"id":"` + recShort + `"}`,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		out, echoed := applyDynamicEchoes(zap.NewNop(), rec, []dynamicEchoPair{{recorded: recShort, live: liveLong}})
		if echoed != 1 {
			t.Fatalf("echoed = %d, want 1", echoed)
		}
		if got := out.Spec.Metadata[models.MetadataBodyDigestsKey]; got != "content-md5=md5" {
			t.Fatalf("MetadataBodyDigestsKey = %q, want %q (etag trimmed)", got, "content-md5=md5")
		}
		wantLine1 := "a=" + liveLong + "; Path=/"
		gotLens := out.Spec.HTTPResp.HeaderLineLengths["Set-Cookie"]
		if !slices.Equal(gotLens, []int{len(wantLine1), len(line2)}) {
			t.Fatalf("HeaderLineLengths[Set-Cookie] = %v, want [%d %d]", gotLens, len(wantLine1), len(line2))
		}
		// Original pooled mock untouched.
		if rec.Spec.Metadata[models.MetadataBodyDigestsKey] != "etag=md5;content-md5=md5" {
			t.Fatalf("pooled mock Metadata mutated: %v", rec.Spec.Metadata)
		}
	})

	t.Run("envrewrite_active_bypasses_url_prefilter", func(t *testing.T) {
		rec := &models.Mock{
			Name: "env-dyn-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.local/pods/pod-rec-1/orders/" + recID,
					Header: map[string]string{"Host": "api.local"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + recID + `"}`},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		}
		envrewrite.Register(stubEnvReqMatcher{}, nil)
		t.Cleanup(func() { envrewrite.Register(nil, nil) })
		ctx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
			{Key: "POD_NAME", Recorded: "pod-rec-1", Replayed: "pod-live-2"},
		})
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		ok, stub, _, err := newHTTP().match(ctx, dynamicHTTPReq(t, "GET", "http://api.local/pods/pod-live-2/orders/"+liveID, ""), db, nil, nil, nil, false)
		if err != nil || !ok || stub == nil || !strings.Contains(stub.Spec.HTTPResp.Body, liveID) {
			t.Fatalf("expected envrewrite+dynamic UUID match, got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})
}

type absentNamesRecorderDb struct {
	*mockMemDb
	excused       map[string]bool
	recordedNames []models.ExcusedAbsentHeader
}

func (d *absentNamesRecorderDb) HasAbsentNames() bool { return len(d.excused) > 0 }
func (d *absentNamesRecorderDb) AbsentNameOK(key string) bool {
	return d.excused[strings.ToLower(key)]
}
func (d *absentNamesRecorderDb) RecordExcusedAbsentHeaderNames(_ *models.Mock, exc []models.ExcusedAbsentHeader) {
	d.recordedNames = append(d.recordedNames, exc...)
}
func (d *absentNamesRecorderDb) AbsentVerdict(*models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	return func(_, _ string) integrations.AbsentHeaderVerdict {
		return integrations.AbsentVerdictNotGoverned
	}
}
