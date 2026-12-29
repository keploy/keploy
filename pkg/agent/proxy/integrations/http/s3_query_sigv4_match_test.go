package http

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func s3Headers(auth, amzDate string) map[string]string {
	return map[string]string{
		"Host":                 "localhost:9000",
		"Authorization":        auth,
		"X-Amz-Date":           amzDate,
		"X-Amz-Content-Sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
}

func s3Recorded(name string, at time.Duration, target, auth, amzDate string, status int, respBody string) *models.Mock {
	u, _ := url.Parse(target)
	params := map[string]string{}
	for k, v := range u.Query() {
		if len(v) > 0 {
			params[k] = v[0]
		}
	}
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        target,
				URLParams:  params,
				Header:     s3Headers(auth, amzDate),
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/xml"},
				Body:       respBody,
			},
			ReqTimestampMock: learnAt.Add(at),
			ResTimestampMock: learnAt.Add(at + 10*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func s3Live(target, auth, amzDate string) *req {
	u, _ := url.Parse(target)
	h := http.Header{}
	for k, v := range s3Headers(auth, amzDate) {
		h.Set(k, v)
	}
	return &req{method: "GET", url: u, header: h}
}

// matchVarWithFlakyHeaders runs the variable/strict replay matcher with the
// same proven default auto-flaky header noise (models.ProvenFlakyHeaderNoise)
// that decodeHTTP injects under KEPLOY_PROVEN=1 (leaving Authorization compared).
func matchVarWithFlakyHeaders(t *testing.T, h *HTTP, db *varDb, r *req) (bool, *models.Mock, *matchDiag) {
	t.Helper()
	ok, stub, diag, err := h.match(context.Background(), r, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	return ok, stub, diag
}

// TestS3GetBucketLocationAcrossTestsInRoundF reproduces Gap A:
// minio-go repeats GET /keploy-code-coverage/?location= (SigV4 signed, 404
// NoSuchBucket) in consecutive tests. In round F, Test 1's call must match
// Test 1's recording cleanly (exact by SigV4 grammar, no header.authorization
// noise written) without triggering false exactlyElsewhere attribution onto
// Test 1 when Test 2 makes the same SigV4 call, and without tying against a
// startup mock of another bucket.
func TestS3GetBucketLocationAcrossTestsInRoundF(t *testing.T) {
	signedHdrs := "host;x-amz-content-sha256;x-amz-date"
	const target = "/keploy-code-coverage/?location="
	const errXML = `<Error><Code>NoSuchBucket</Code></Error>`

	t.Run("proven=1_consecutive_tests_no_elsewhere_collision", func(t *testing.T) {
		h, n, opts := learnOn(t)
		m1 := s3Recorded("mock-1", 1*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100001Z", 404, errXML)
		m2 := s3Recorded("mock-2", 5*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100005Z", 404, errXML)

		tr := learn.NewTracker()
		tr.Begin()
		db1 := &learnDb{perTest: []*models.Mock{m1}, staged: []*models.Mock{m1, m2}}
		ctx := learn.WithTracker(context.Background(), tr)

		live1 := s3Live(target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100101Z")
		served1, miss1, err := h.learnMatch(ctx, live1, db1, n, opts)
		if err != nil || miss1 != nil || served1 == nil {
			t.Fatalf("test 1 GET ?location= failed: served=%v miss=%+v err=%v", served1, miss1, err)
		}
		if len(db1.consumed) != 1 {
			t.Fatalf("test 1 consumed %d mocks, want 1", len(db1.consumed))
		}
		m1After := db1.consumed[0]
		if len(m1After.Spec.ReqBodyNoise) != 0 {
			t.Fatalf("test 1 persisted unexpected noise %v on SigV4 exact call", m1After.Spec.ReqBodyNoise)
		}
		tr.End()

		// Test 2 runs with m1After still staged from Test 1.
		tr.Begin()
		db2 := &learnDb{
			perTest: []*models.Mock{m2},
			staged:  []*models.Mock{&m1After, m2},
		}
		live2 := s3Live(target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(4)), "20261205T100105Z")
		served2, miss2, err := h.learnMatch(ctx, live2, db2, n, opts)
		if err != nil || miss2 != nil || served2 == nil {
			t.Fatalf("test 2 GET ?location= failed (Gap A): served=%v miss=%+v err=%v", served2, miss2, err)
		}
		if served2.Name != "mock-2" {
			t.Fatalf("test 2 served %s, want mock-2", served2.Name)
		}
		tr.End()

		// Round C replay with fresh SigV4 signatures on both mocks must pass.
		// Under the shared header rule, Authorization is not a RequestMeaningHeader
		// so a changed SigV4 region ranks candidates rather than refusing when
		// only one recording exists.
		m2After := db2.consumed[0]
		for _, tc := range []struct {
			name   string
			mock   *models.Mock
			auth   string
			wantOK bool
		}{
			{"replay_mock1_fresh_sig", &m1After, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(5)), true},
			{"replay_mock2_fresh_sig", &m2After, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(6)), true},
			{"replay_mock2_wrong_region", &m2After, sigV4("test", "20261205", "eu-west-1", "s3", signedHdrs, sig(7)), true},
		} {
			got, _ := strictMatch(t, s3Live(target, tc.auth, "20261205T100200Z"), nil, nil, nil, tc.mock)
			if (got != nil) != tc.wantOK {
				t.Errorf("%s: matched=%v, want %v", tc.name, got != nil, tc.wantOK)
			}
		}
	})

	t.Run("proven=1_startup_bucket_does_not_tie_with_test_bucket", func(t *testing.T) {
		h, n, opts := learnOn(t)
		startup := s3Recorded("mock-startup", 0, "/keploy-code-coverage/?location=", sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100000Z", 404, errXML)
		startup.TestModeInfo.Lifetime = models.LifetimeSession
		startup.Spec.ReqBodyNoise = map[string][]string{"header.authorization": {}}
		own := s3Recorded("mock-own", 2*time.Second, "/keploy-k8s-mocks/?location=", sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100002Z", 200, `<LocationConstraint/>`)

		tr := learn.NewTracker()
		tr.Begin()
		db := &learnDb{perTest: []*models.Mock{own}, mockMemDb: mockMemDb{mocks: []*models.Mock{startup}}}
		ctx := learn.WithTracker(context.Background(), tr)

		liveReq := s3Live("/keploy-k8s-mocks/?location=", sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100102Z")
		served, miss, err := h.learnMatch(ctx, liveReq, db, n, opts)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("test GET /keploy-k8s-mocks/?location= tied with startup mock (Gap A): served=%v miss=%+v err=%v", served, miss, err)
		}
		if served.Name != "mock-own" {
			t.Fatalf("served %s, want mock-own", served.Name)
		}
	})

	t.Run("proven=1_multiple_identical_probes_in_one_test_and_extra_refused", func(t *testing.T) {
		h, n, opts := learnOn(t)
		m1 := s3Recorded("mock-1", 1*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100001Z", 404, errXML)
		m2 := s3Recorded("mock-2", 2*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100002Z", 404, errXML)
		m3 := s3Recorded("mock-3", 3*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100003Z", 404, errXML)

		tr := learn.NewTracker()
		tr.Begin()
		db := &learnDb{perTest: []*models.Mock{m1, m2, m3}}
		ctx := learn.WithTracker(context.Background(), tr)

		for i, want := range []string{"mock-1", "mock-2", "mock-3"} {
			served, miss, err := h.learnMatch(ctx, s3Live(target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(10+i)), "20261205T100101Z"), db, n, opts)
			if err != nil || miss != nil || served == nil || served.Name != want {
				t.Fatalf("call %d: served=%v miss=%+v err=%v; want %s", i+1, served, miss, err, want)
			}
		}
		// 4th unmocked call must be refused as one call more than recorded.
		served, miss, err := h.learnMatch(ctx, s3Live(target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(99)), "20261205T100109Z"), db, n, opts)
		if err != nil || served != nil || miss == nil {
			t.Fatalf("4th extra call: served=%v miss=%+v err=%v; want miss", served, miss, err)
		}
	})

	t.Run("proven=1_round_F_refuses_changed_sigv4_scope_or_scheme", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			auth string
		}{
			{"different_region", sigV4("test", "20261205", "eu-west-1", "s3", signedHdrs, sig(2))},
			{"different_service", sigV4("test", "20261205", "us-east-1", "sqs", signedHdrs, sig(2))},
			{"different_signed_headers", sigV4("test", "20261205", "us-east-1", "s3", "host;x-amz-date", sig(2))},
			{"non_sigv4_scheme", "Bearer not-sigv4"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, n, opts := learnOn(t)
				m := s3Recorded("mock-1", 1*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100001Z", 404, errXML)
				tr := learn.NewTracker()
				tr.Begin()
				db := &learnDb{perTest: []*models.Mock{m}}
				ctx := learn.WithTracker(context.Background(), tr)

				served, miss, err := h.learnMatch(ctx, s3Live(target, tc.auth, "20261205T100101Z"), db, n, opts)
				if err != nil || served != nil || miss == nil || miss.res.Reason != models.MissRequestChanged {
					t.Fatalf("%s: served=%v miss=%+v err=%v; want MissRequestChanged", tc.name, served, miss, err)
				}
				if len(db.consumed) != 0 {
					t.Fatalf("%s: mock was unexpectedly consumed", tc.name)
				}
			})
		}
	})

	t.Run("proven=1_user_authorization_noise_and_pattern_respected", func(t *testing.T) {
		h, _, opts := learnOn(t)
		rec := s3Recorded("mock-1", 1*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100001Z", 404, errXML)
		liveEU := s3Live(target, sigV4("test", "20261205", "eu-west-1", "s3", signedHdrs, sig(2)), "20261205T100101Z")
		liveAP := s3Live(target, sigV4("test", "20261205", "ap-south-1", "s3", signedHdrs, sig(3)), "20261205T100102Z")

		// Global user noise header.authorization: [] overrides SigV4 strictness.
		optsGlobal := opts
		optsGlobal.NoiseConfig = map[string]map[string][]string{"header": {"authorization": {}}}
		nGlobal := h.newLearnNoise(optsGlobal, nil, nil)
		dbGlobal := &learnDb{perTest: []*models.Mock{rec}}
		if served, miss, err := h.learnMatch(context.Background(), liveEU, dbGlobal, nGlobal, optsGlobal); err != nil || miss != nil || served == nil {
			t.Fatalf("user global header.authorization noise should excuse changed region: served=%v miss=%+v err=%v", served, miss, err)
		}
		if len(dbGlobal.consumed) != 1 || len(dbGlobal.consumed[0].Spec.ReqBodyNoise) != 0 {
			t.Fatalf("user global header.authorization noise must match exact without writing learned noise, got consumed=%d noise=%v", len(dbGlobal.consumed), dbGlobal.consumed[0].Spec.ReqBodyNoise)
		}

		// User pattern on header.authorization (guarded) decides allowed values.
		optsPat := opts
		optsPat.NoiseConfig = map[string]map[string][]string{
			"header": {"authorization": {`^AWS4-HMAC-SHA256 Credential=test/[0-9]{8}/(us-east-1|eu-west-1)/s3/aws4_request,`}},
		}
		nPat := h.newLearnNoise(optsPat, nil, nil)
		dbPatOK := &learnDb{perTest: []*models.Mock{rec}}
		if served, miss, err := h.learnMatch(context.Background(), liveEU, dbPatOK, nPat, optsPat); err != nil || miss != nil || served == nil {
			t.Fatalf("user pattern matching eu-west-1 should excuse: served=%v miss=%+v err=%v", served, miss, err)
		}
		dbPatFail := &learnDb{perTest: []*models.Mock{rec}}
		if served, miss, err := h.learnMatch(context.Background(), liveAP, dbPatFail, nPat, optsPat); err != nil || served != nil || miss == nil {
			t.Fatalf("user pattern should reject ap-south-1: served=%v miss=%+v err=%v", served, miss, err)
		}
	})

	t.Run("proven=unset_replays_get_bucket_location", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newHTTP()
		m := s3Recorded("mock-1", 1*time.Second, target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100001Z", 404, errXML)
		db := &mockMemDb{mocks: []*models.Mock{m}, deleteFilteredReturn: true}
		liveReq := s3Live(target, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100101Z")
		ok, matched, diag, err := h.match(context.Background(), liveReq, db, models.FlakyHeaderNoise(), nil, nil, true, false, false, false, false)
		if err != nil || !ok || matched == nil {
			t.Fatalf("proven=unset GET ?location= failed: ok=%v matched=%v diag=%+v err=%v", ok, matched, diag, err)
		}
	})
}

// TestS3ListObjectsV2PrefixWithAppID reproduces Gap B:
// ListObjectsV2 sends delimiter=&encoding-type=url&fetch-owner=true&list-type=2
// and prefix=keploy.io%2Fdedup-archive%2F<appID>%2F (or cc%2F<appID>%2F),
// where <appID> is a UUID sent whole by an earlier call in the test.
func TestS3ListObjectsV2PrefixWithAppID(t *testing.T) {
	signedHdrs := "host;x-amz-content-sha256;x-amz-date"
	recAppID := "da553fcf-ce8e-4034-88a7-9d7717ec83ee"
	fAppID := "11111111-2222-3333-4444-555555555555"
	cAppID := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	wrongAppID := "00000000-1111-2222-3333-444444444444"

	k8sURL := func(id string) string {
		return "/keploy-k8s-mocks/?delimiter=&encoding-type=url&fetch-owner=true&list-type=2&prefix=keploy.io%2Fdedup-archive%2F" + id + "%2F"
	}
	ccURL := func(id string) string {
		return "/keploy-code-coverage/?delimiter=&encoding-type=url&fetch-owner=true&list-type=2&prefix=cc%2F" + id + "%2F"
	}
	const listXML = `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`

	t.Run("proven=1_learns_and_replays_appID_inside_prefix", func(t *testing.T) {
		h, n, opts := learnOn(t)

		recs := func() []*models.Mock {
			return []*models.Mock{
				learnRecorded("mock-create", 0, "POST", "/v1/apps", `{"appId":"`+recAppID+`","name":"demo"}`, nil, `{"ok":true}`),
				s3Recorded("mock-s3-k8s", 2*time.Second, k8sURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100002Z", 200, listXML),
				s3Recorded("mock-s3-cc", 3*time.Second, ccURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100003Z", 200, listXML),
			}
		}

		tr := learn.NewTracker()
		tr.Begin()
		db := &learnDb{perTest: recs()}
		ctx := learn.WithTracker(context.Background(), tr)

		// 1. Earlier call binds appId whole.
		liveCreate := live("POST", "/v1/apps", `{"appId":"`+fAppID+`","name":"demo"}`, nil)
		if served, miss, err := h.learnMatch(ctx, liveCreate, db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F create failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		// 2. S3 ListObjectsV2 on keploy-k8s-mocks carrying appId in url.query.prefix.
		liveK8s := s3Live(k8sURL(fAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100102Z")
		if served, miss, err := h.learnMatch(ctx, liveK8s, db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F S3 ListObjectsV2 keploy-k8s-mocks failed (Gap B): served=%v miss=%+v err=%v", served, miss, err)
		}
		// 3. S3 ListObjectsV2 on keploy-code-coverage carrying appId in url.query.prefix.
		liveCC := s3Live(ccURL(fAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(4)), "20261205T100103Z")
		if served, miss, err := h.learnMatch(ctx, liveCC, db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F S3 ListObjectsV2 keploy-code-coverage failed (Gap B): served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		// Persist learned binds/uses onto the mock set and verify exact variable places (zero noise).
		learnedMocks := learnedOnto(recs(), db.consumed)
		if len(learnedMocks[1].Spec.ReqBodyNoise) != 0 || learnedMocks[1].Spec.Variables["appId"].Use[0] != "url.query.prefix|urltoken.3" {
			t.Fatalf("mock-s3-k8s: noise=%v vars=%+v; want url.query.prefix|urltoken.3 with no noise", learnedMocks[1].Spec.ReqBodyNoise, learnedMocks[1].Spec.Variables)
		}
		if len(learnedMocks[2].Spec.ReqBodyNoise) != 0 || learnedMocks[2].Spec.Variables["appId"].Use[0] != "url.query.prefix|urltoken.1" {
			t.Fatalf("mock-s3-cc: noise=%v vars=%+v; want url.query.prefix|urltoken.1 with no noise", learnedMocks[2].Spec.ReqBodyNoise, learnedMocks[2].Spec.Variables)
		}

		// Replay in Round C with a third UUID and fresh SigV4 signatures + X-Amz-Date.
		vdb := &varDb{perTest: learnedMocks}
		if ok, _, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("POST", "/v1/apps", `{"appId":"`+cAppID+`","name":"demo"}`, nil)); !ok {
			t.Fatalf("round C create failed: diag=%+v", diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, s3Live(k8sURL(cAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(5)), "20261205T100202Z")); !ok || m.Name != "mock-s3-k8s" {
			t.Fatalf("round C S3 keploy-k8s-mocks failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, s3Live(ccURL(cAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(6)), "20261205T100203Z")); !ok || m.Name != "mock-s3-cc" {
			t.Fatalf("round C S3 keploy-code-coverage failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}

		// Negative replay checks: wrong appID, mutated static prefix, wrong SigV4 region, missing delimiter must miss.
		for _, neg := range []struct {
			name string
			req  *req
		}{
			{"wrong_appID", s3Live(k8sURL(wrongAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(7)), "20261205T100204Z")},
			{"mutated_static_prefix", s3Live("/keploy-k8s-mocks/?delimiter=&encoding-type=url&fetch-owner=true&list-type=2&prefix=other.io%2Fdedup-archive%2F"+cAppID+"%2F", sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(8)), "20261205T100205Z")},
			{"wrong_sigv4_region", s3Live(k8sURL(cAppID), sigV4("test", "20261205", "eu-west-1", "s3", signedHdrs, sig(9)), "20261205T100206Z")},
			{"missing_delimiter_param", s3Live("/keploy-k8s-mocks/?encoding-type=url&fetch-owner=true&list-type=2&prefix=keploy.io%2Fdedup-archive%2F"+cAppID+"%2F", sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(10)), "20261205T100207Z")},
			{"wrong_sigv4_service", s3Live(k8sURL(cAppID), sigV4("test", "20261205", "us-east-1", "sqs", signedHdrs, sig(11)), "20261205T100208Z")},
		} {
			negDB := &varDb{perTest: learnedOnto(recs(), db.consumed)}
			if ok, _, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("POST", "/v1/apps", `{"appId":"`+cAppID+`","name":"demo"}`, nil)); !ok {
				t.Fatalf("%s: setup create failed", neg.name)
			}
			if ok, m, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, neg.req); ok {
				t.Errorf("%s: unexpectedly matched %s; want miss", neg.name, m.Name)
			}
		}
	})

	t.Run("proven=1_cross_protocol_mongo_insert_binds_s3_prefix", func(t *testing.T) {
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		// Simulate an earlier MongoDB insert recording that sent appId whole.
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert",
			At:   learnAt,
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0.appId", Type: learn.String, Value: recAppID},
				Live:  fAppID,
				Place: "body.docs.msgs.0.appId",
			}},
		})
		recCC := s3Recorded("mock-s3-cc", 3*time.Second, ccURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100003Z", 200, listXML)
		db := &learnDb{perTest: []*models.Mock{recCC}}
		ctx := learn.WithTracker(context.Background(), tr)

		liveCC := s3Live(ccURL(fAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(4)), "20261205T100103Z")
		served, miss, err := h.learnMatch(ctx, liveCC, db, n, opts)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("cross-protocol mongo->S3 failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if got := db.consumed[0].Spec.Learned()["appId"]; len(got.Use) != 1 || got.Use[0] != "url.query.prefix|urltoken.1" || got.Recorded != recAppID {
			t.Fatalf("cross-protocol S3 variable = %+v (all=%+v); want use url.query.prefix|urltoken.1 recorded %s", got, db.consumed[0].Spec.Learned(), recAppID)
		}
	})

	t.Run("proven=1_round_F_refuses_mutated_surrounding_prefix", func(t *testing.T) {
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		db := &learnDb{perTest: []*models.Mock{
			learnRecorded("mock-create", 0, "POST", "/v1/apps", `{"appId":"`+recAppID+`","name":"demo"}`, nil, `{"ok":true}`),
			s3Recorded("mock-s3-k8s", 2*time.Second, k8sURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100002Z", 200, listXML),
		}}
		ctx := learn.WithTracker(context.Background(), tr)
		if served, miss, err := h.learnMatch(ctx, live("POST", "/v1/apps", `{"appId":"`+fAppID+`","name":"demo"}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("setup create failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		mutatedURL := "/keploy-k8s-mocks/?delimiter=&encoding-type=url&fetch-owner=true&list-type=2&prefix=other.io%2Fdedup-archive%2F" + fAppID + "%2F"
		served, miss, err := h.learnMatch(ctx, s3Live(mutatedURL, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100102Z"), db, n, opts)
		if err != nil || served != nil || miss == nil || miss.res.Reason != models.MissRequestChanged || !strings.Contains(miss.res.Why, "inside a longer value") {
			t.Fatalf("mutated surrounding prefix: served=%v miss=%+v err=%v; want MissRequestChanged inside a longer value", served, miss, err)
		}
	})

	t.Run("proven=1_repeated_same_prefix_s3_calls_no_overlap", func(t *testing.T) {
		h, n, opts := learnOn(t)
		recs := func() []*models.Mock {
			return []*models.Mock{
				learnRecorded("mock-create", 1*time.Second, "POST", "/v1/apps", `{"appId":"`+recAppID+`","name":"demo"}`, nil, `{"ok":true}`),
				s3Recorded("mock-s3-cc-1", 2*time.Second, ccURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100002Z", 200, listXML),
				s3Recorded("mock-s3-cc-2", 3*time.Second, ccURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100003Z", 200, listXML),
			}
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		db := &learnDb{perTest: recs()}

		if served, miss, err := h.learnMatch(ctx, live("POST", "/v1/apps", `{"appId":"`+fAppID+`","name":"demo"}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F create failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, s3Live(ccURL(fAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(3)), "20261205T100102Z"), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F first S3 call failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, s3Live(ccURL(fAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(4)), "20261205T100103Z"), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F second identical-prefix S3 call failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		learnedMocks := learnedOnto(recs(), db.consumed)
		// mock-s3-cc-1 and mock-s3-cc-2 must both use appId at url.query.prefix|urltoken.1
		// with NO overlapping whole-leaf bind on mock-s3-cc-1.
		for _, idx := range []int{1, 2} {
			vars := learnedMocks[idx].Spec.Variables
			if len(vars) != 1 || len(vars["appId"].Use) != 1 || vars["appId"].Use[0] != "url.query.prefix|urltoken.1" || vars["appId"].Bind != "" {
				t.Fatalf("mock %s vars=%+v; want single appId Use url.query.prefix|urltoken.1 and no overlapping Bind", learnedMocks[idx].Name, vars)
			}
		}

		// Round C replay must pass all 3 calls cleanly without variable_mismatch.
		vdb := &varDb{perTest: learnedMocks}
		if ok, _, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("POST", "/v1/apps", `{"appId":"`+cAppID+`","name":"demo"}`, nil)); !ok {
			t.Fatalf("round C create failed: diag=%+v", diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, s3Live(ccURL(cAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(5)), "20261205T100202Z")); !ok || m.Name != "mock-s3-cc-1" {
			t.Fatalf("round C first S3 call failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, s3Live(ccURL(cAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(6)), "20261205T100203Z")); !ok || m.Name != "mock-s3-cc-2" {
			t.Fatalf("round C second S3 call failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		// Wrong appID on the second call must still be rejected.
		negDB := &varDb{perTest: learnedOnto(recs(), db.consumed)}
		if ok, _, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("POST", "/v1/apps", `{"appId":"`+cAppID+`","name":"demo"}`, nil)); !ok {
			t.Fatal("neg setup create failed")
		}
		if ok, _, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, s3Live(ccURL(cAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(7)), "20261205T100204Z")); !ok {
			t.Fatal("neg setup first S3 failed")
		}
		if ok, m, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, s3Live(ccURL(wrongAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(8)), "20261205T100205Z")); ok {
			t.Fatalf("round C unexpectedly accepted wrong appId on second S3 call %s", m.Name)
		}
	})

	t.Run("proven=1_repeated_bearer_token_calls_no_overlap", func(t *testing.T) {
		h, n, opts := learnOn(t)
		recTok := "tok-rec-11111111-2222-3333-4444-555555555555"
		fTok := "tok-f-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		cTok := "tok-c-99999999-8888-7777-6666-555555555555"
		wrongTok := "tok-x-00000000-0000-0000-0000-000000000000"
		recs := func() []*models.Mock {
			return []*models.Mock{
				learnRecorded("mock-login", 1*time.Second, "POST", "/v1/login", `{"token":"`+recTok+`"}`, nil, `{"ok":true}`),
				learnRecorded("mock-me", 2*time.Second, "GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + recTok}, `{"user":"a"}`),
				learnRecorded("mock-orders", 3*time.Second, "GET", "/v1/orders", "", map[string]string{"Authorization": "Bearer " + recTok}, `{"orders":[]}`),
			}
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		db := &learnDb{perTest: recs()}

		if served, miss, err := h.learnMatch(ctx, live("POST", "/v1/login", `{"token":"`+fTok+`"}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F login failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + fTok}), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F /v1/me failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/orders", "", map[string]string{"Authorization": "Bearer " + fTok}), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F /v1/orders failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		learnedMocks := learnedOnto(recs(), db.consumed)
		for _, idx := range []int{1, 2} {
			vars := learnedMocks[idx].Spec.Variables
			if len(vars) != 1 || len(vars["token"].Use) != 1 || vars["token"].Use[0] != "header.authorization|token.1" || vars["token"].Bind != "" {
				t.Fatalf("mock %s vars=%+v; want single token Use header.authorization|token.1 and no overlapping Bind", learnedMocks[idx].Name, vars)
			}
		}

		vdb := &varDb{perTest: learnedMocks}
		if ok, _, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("POST", "/v1/login", `{"token":"`+cTok+`"}`, nil)); !ok {
			t.Fatalf("round C login failed: diag=%+v", diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + cTok})); !ok || m.Name != "mock-me" {
			t.Fatalf("round C /v1/me failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("GET", "/v1/orders", "", map[string]string{"Authorization": "Bearer " + cTok})); !ok || m.Name != "mock-orders" {
			t.Fatalf("round C /v1/orders failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		negDB := &varDb{perTest: learnedOnto(recs(), db.consumed)}
		if ok, _, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("POST", "/v1/login", `{"token":"`+cTok+`"}`, nil)); !ok {
			t.Fatal("neg setup login failed")
		}
		if ok, _, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + wrongTok})); ok {
			t.Fatal("round C unexpectedly accepted wrong bearer token on /v1/me")
		}
	})

	t.Run("proven=unset_replays_list_objects_v2", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newHTTP()
		m1 := s3Recorded("mock-s3-k8s", 2*time.Second, k8sURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(1)), "20261205T100002Z", 200, listXML)
		m2 := s3Recorded("mock-s3-cc", 3*time.Second, ccURL(recAppID), sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(2)), "20261205T100003Z", 200, listXML)
		db := &mockMemDb{mocks: []*models.Mock{m1, m2}, deleteFilteredReturn: true}

		for _, tc := range []struct {
			name string
			url  string
			want string
		}{
			{"k8s_mocks", k8sURL(cAppID), "mock-s3-k8s"},
			{"code_coverage", ccURL(cAppID), "mock-s3-cc"},
		} {
			liveReq := s3Live(tc.url, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(9)), "20261205T100200Z")
			ok, matched, diag, err := h.match(context.Background(), liveReq, db, models.FlakyHeaderNoise(), nil, nil, true, false, false, false, false)
			if err != nil || !ok || matched == nil || matched.Name != tc.want {
				t.Errorf("%s: ok=%v matched=%v want=%s diag=%+v err=%v", tc.name, ok, matched, tc.want, diag, err)
			}
		}
	})
}
