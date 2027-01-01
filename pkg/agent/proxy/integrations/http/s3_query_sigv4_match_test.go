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

		// Round C replay with fresh SigV4 signatures on both mocks must pass,
		// while a changed SigV4 region must still be rejected.
		m2After := db2.consumed[0]
		for _, tc := range []struct {
			name   string
			mock   *models.Mock
			auth   string
			wantOK bool
		}{
			{"replay_mock1_fresh_sig", &m1After, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(5)), true},
			{"replay_mock2_fresh_sig", &m2After, sigV4("test", "20261205", "us-east-1", "s3", signedHdrs, sig(6)), true},
			{"replay_mock2_wrong_region", &m2After, sigV4("test", "20261205", "eu-west-1", "s3", signedHdrs, sig(7)), false},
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

// TestLegacySigV4AuthorizationVariableMatchesAcrossSecondBoundary reproduces
// the unconsumed-mock flake on legacy recordings where repeated S3
// GET /<bucket>/?location= calls in one test fell in the same wall-clock second
// at record time and bound header.Authorization as a cross-call variable. When
// replay straddles a 1-second boundary (fresh SigV4 HMAC signature on a later
// call), matching must check the structural SigV4 parts (sigV4PartsHold /
// sigV4AuthorizationDiffs) rather than exact HMAC equality, while still
// failing closed on region, service, terminator, signed-headers, or scheme
// changes, and keeping exact matching for non-SigV4 Bearer variables.
func TestLegacySigV4AuthorizationVariableMatchesAcrossSecondBoundary(t *testing.T) {
	const (
		signedHdrs = "host;x-amz-content-sha256;x-amz-date"
		target     = "/keploy-k8s-mocks/?location="
		errXML     = `<Error><Code>NoSuchBucket</Code></Error>`
	)
	recAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(1))

	makeLegacyMocks := func() []*models.Mock {
		m1 := s3Recorded("mock-1272", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		m1.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Bind: "header.Authorization"},
		}
		m2 := s3Recorded("mock-1273", 1*time.Second+20*time.Millisecond, target, recAuth, "20261209T181737Z", 404, errXML)
		m2.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Use: []string{"header.Authorization"}},
		}
		m3 := s3Recorded("mock-1274", 1*time.Second+40*time.Millisecond, target, recAuth, "20261209T181737Z", 404, errXML)
		m3.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Use: []string{"header.Authorization"}},
		}
		return []*models.Mock{m1, m2, m3}
	}

	t.Run("three_s3_calls_straddling_second_boundary_all_match", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		db := &varDb{perTest: makeLegacyMocks()}
		h := newHTTP()
		calls := []struct {
			wantMock string
			auth     string
			amzDate  string
		}{
			{"mock-1272", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(10)), "20261209T181737Z"},
			{"mock-1273", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(10)), "20261209T181737Z"},
			{"mock-1274", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(11)), "20261209T181738Z"},
		}
		for i, c := range calls {
			ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, c.auth, c.amzDate))
			if !ok || stub == nil || stub.Name != c.wantMock {
				t.Fatalf("call %d (%s): ok=%v stub=%v diag=%+v", i+1, c.wantMock, ok, stub, diag)
			}
		}
	})

	t.Run("proven=unset_replays_legacy_sigv4_s3_calls", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		db := &varDb{perTest: makeLegacyMocks()}
		h := newHTTP()
		calls := []struct {
			wantMock string
			auth     string
			amzDate  string
		}{
			{"mock-1272", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(10)), "20261209T181737Z"},
			{"mock-1273", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(10)), "20261209T181737Z"},
			{"mock-1274", sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(11)), "20261209T181738Z"},
		}
		for i, c := range calls {
			ok, stub, diag, err := h.match(context.Background(), s3Live(target, c.auth, c.amzDate), db, models.FlakyHeaderNoise(), nil, nil, true, false, false, false, false)
			if err != nil || !ok || stub == nil || stub.Name != c.wantMock {
				t.Fatalf("proven=unset call %d (%s): ok=%v stub=%v diag=%+v err=%v", i+1, c.wantMock, ok, stub, diag, err)
			}
		}
	})

	t.Run("use_only_sigv4_mock_matches_before_bind_mock_arrives", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		// Out-of-order replay: only the Use-only mock is present (or arrives
		// before the Bind mock). Structural SigV4 match still holds.
		useOnly := makeLegacyMocks()[2]
		db := &varDb{perTest: []*models.Mock{useOnly}}
		h := newHTTP()
		liveAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(22))
		ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, liveAuth, "20261209T181738Z"))
		if !ok || stub == nil || stub.Name != "mock-1274" {
			t.Fatalf("out-of-order SigV4 Use-only mock failed: ok=%v stub=%v diag=%+v", ok, stub, diag)
		}
	})

	t.Run("two_distinct_legacy_sigv4_binds_same_live_second_do_not_collide", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		recAuth2 := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(2))
		m1 := s3Recorded("mock-a", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		m1.Spec.Variables = models.MockVariables{
			"auth1": {Recorded: recAuth, Bind: "header.Authorization"},
		}
		m2 := s3Recorded("mock-b", 2*time.Second, target, recAuth2, "20261209T181738Z", 404, errXML)
		m2.Spec.Variables = models.MockVariables{
			"auth2": {Recorded: recAuth2, Bind: "header.Authorization"},
		}
		db := &varDb{perTest: []*models.Mock{m1, m2}}
		h := newHTTP()
		sameLive := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(30))
		if ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, sameLive, "20261209T181740Z")); !ok || stub.Name != "mock-a" {
			t.Fatalf("first bind failed: ok=%v stub=%v diag=%+v", ok, stub, diag)
		}
		if ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, sameLive, "20261209T181740Z")); !ok || stub.Name != "mock-b" {
			t.Fatalf("second distinct SigV4 bind collided on same second: ok=%v stub=%v diag=%+v", ok, stub, diag)
		}
	})

	t.Run("legacy_sigv4_alongside_normal_variable_enforces_normal_variable", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		const recID = "app-rec-111"
		const liveID = "app-live-222"
		const wrongID = "app-wrong-999"
		urlOf := func(id string) string { return "/keploy-k8s-mocks/?list-type=2&prefix=" + id }
		m1 := s3Recorded("mock-list-1", 1*time.Second, urlOf(recID), recAuth, "20261209T181737Z", 200, `<ListBucketResult/>`)
		m1.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Bind: "header.Authorization"},
			"prefix":        {Recorded: recID, Bind: "url.query.prefix"},
		}
		m2 := s3Recorded("mock-list-2", 2*time.Second, urlOf(recID), recAuth, "20261209T181737Z", 200, `<ListBucketResult/>`)
		m2.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Use: []string{"header.Authorization"}},
			"prefix":        {Recorded: recID, Use: []string{"url.query.prefix"}},
		}
		db := &varDb{perTest: []*models.Mock{m1, m2}}
		h := newHTTP()
		if ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(urlOf(liveID), sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(40)), "20261209T181737Z")); !ok || stub.Name != "mock-list-1" {
			t.Fatalf("first list failed: ok=%v stub=%v diag=%+v", ok, stub, diag)
		}
		// Wrong prefix must still fail even when SigV4 structure holds.
		if ok, _, _ := matchVarWithFlakyHeaders(t, h, db, s3Live(urlOf(wrongID), sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(41)), "20261209T181738Z")); ok {
			t.Fatal("accepted wrong query.prefix alongside legacy SigV4 variable")
		}
		// Correct prefix with a fresh second's SigV4 signature must pass.
		if ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(urlOf(liveID), sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(42)), "20261209T181738Z")); !ok || stub.Name != "mock-list-2" {
			t.Fatalf("second list failed across second boundary: ok=%v stub=%v diag=%+v", ok, stub, diag)
		}
	})

	t.Run("structural_sigv4_mismatches_still_rejected", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		cases := []struct {
			name   string
			auth   string
			wantOK bool
		}{
			{"different_access_key_allowed", sigV4("OTHERKEY", "20261209", "us-east-1", "s3", signedHdrs, sig(12)), true},
			{"different_region_rejected", sigV4("minioadmin", "20261209", "eu-west-1", "s3", signedHdrs, sig(13)), false},
			{"different_service_rejected", sigV4("minioadmin", "20261209", "us-east-1", "sqs", signedHdrs, sig(14)), false},
			{"different_signed_headers_rejected", sigV4("minioadmin", "20261209", "us-east-1", "s3", "host;x-amz-date", sig(15)), false},
			{"different_terminator_rejected", "AWS4-HMAC-SHA256 Credential=minioadmin/20261209/us-east-1/s3/other_request, SignedHeaders=" + signedHdrs + ", Signature=" + sig(16), false},
			{"bearer_scheme_rejected", "Bearer not-a-sigv4-header", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := &varDb{perTest: makeLegacyMocks()}
				h := newHTTP()
				first := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(10))
				if ok, _, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, first, "20261209T181737Z")); !ok {
					t.Fatalf("setup call 1 failed: diag=%+v", diag)
				}
				ok, _, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, tc.auth, "20261209T181738Z"))
				if ok != tc.wantOK {
					t.Fatalf("%s: matched=%v, want %v (diag=%+v)", tc.name, ok, tc.wantOK, diag)
				}
			})
		}
	})

	t.Run("non_sigv4_bearer_variable_still_enforced_strictly", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		recBearer := "Bearer rec-tok-1"
		m1 := learnRecorded("mock-b1", 1*time.Second, "GET", "/v1/me", "", map[string]string{"Authorization": recBearer}, `{"ok":1}`)
		m1.Spec.Variables = models.MockVariables{"auth": {Recorded: recBearer, Bind: "header.Authorization"}}
		m2 := learnRecorded("mock-b2", 2*time.Second, "GET", "/v1/orders", "", map[string]string{"Authorization": recBearer}, `{"ok":2}`)
		m2.Spec.Variables = models.MockVariables{"auth": {Recorded: recBearer, Use: []string{"header.Authorization"}}}
		db := &varDb{perTest: []*models.Mock{m1, m2}}
		h := newHTTP()
		if ok, _, diag := matchVarWithFlakyHeaders(t, h, db, live("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer live-tok-A"})); !ok {
			t.Fatalf("bearer bind call failed: diag=%+v", diag)
		}
		if ok, _, _ := matchVarWithFlakyHeaders(t, h, db, live("GET", "/v1/orders", "", map[string]string{"Authorization": "Bearer live-tok-B"})); ok {
			t.Fatal("non-SigV4 Bearer variable unexpectedly accepted a different token")
		}
	})

	t.Run("holdsAt_negative_guards_and_direct_sigv4_rejection", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		liveDiffSig := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(50))
		liveWrongRegion := sigV4("minioadmin", "20261209", "eu-west-1", "s3", signedHdrs, sig(51))

		// Direct holdsAt call must reject wrong SigV4 region even without fitVariables's pre-check.
		authMock := s3Recorded("mock-direct", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		authMock.Spec.Variables = models.MockVariables{"authorization": {Recorded: recAuth, Use: []string{"header.Authorization"}}}
		decls, bad := readDecls(authMock)
		if bad != "" || len(decls) != 1 {
			t.Fatalf("readDecls: bad=%q len=%d", bad, len(decls))
		}
		d := decls[0]
		vp := d.requestPlaces()[0]
		if p := holdsAt("mock-direct", d, d.requestPlaces(), recAuth, "mock-1", "header.Authorization", "", map[string]held{vp.key(): {value: liveDiffSig}}, false); p != nil {
			t.Fatalf("holdsAt rejected valid SigV4 signature change: %+v", p)
		}
		if p := holdsAt("mock-direct", d, d.requestPlaces(), recAuth, "mock-1", "header.Authorization", "", map[string]held{vp.key(): {value: liveWrongRegion}}, false); p == nil {
			t.Fatal("holdsAt unexpectedly accepted wrong SigV4 region")
		}

		// Negative guard: non-Authorization header carrying SigV4 text stays exact-matched.
		otherHdr := learnRecorded("mock-x", 1*time.Second, "GET", "/v1/x", "", map[string]string{"X-Custom-Auth": recAuth}, `{"ok":1}`)
		otherHdr.Spec.Variables = models.MockVariables{"xauth": {Recorded: recAuth, Use: []string{"header.X-Custom-Auth"}}}
		dOther, bad := readDecls(otherHdr)
		if bad != "" || len(dOther) != 1 {
			t.Fatalf("readDecls otherHdr: bad=%q", bad)
		}
		vpOther := dOther[0].requestPlaces()[0]
		if isSigV4AuthVar(dOther[0], vpOther) {
			t.Fatal("isSigV4AuthVar returned true for non-Authorization header")
		}
		if p := holdsAt("mock-x", dOther[0], dOther[0].requestPlaces(), recAuth, "mock-1", "header.X-Custom-Auth", "", map[string]held{vpOther.key(): {value: liveDiffSig}}, false); p == nil {
			t.Fatal("holdsAt unexpectedly relaxed non-Authorization header")
		}

		// Negative guard: given.* variable on header.Authorization stays exact-matched.
		givenMock := s3Recorded("mock-given", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		givenMock.Spec.Variables = models.MockVariables{models.GivenPrefix + "auth": {Recorded: recAuth, Use: []string{"header.Authorization"}}}
		dGiven, bad := readDecls(givenMock)
		if bad != "" || len(dGiven) != 1 {
			t.Fatalf("readDecls givenMock: bad=%q", bad)
		}
		if isSigV4AuthVar(dGiven[0], dGiven[0].requestPlaces()[0]) {
			t.Fatal("isSigV4AuthVar returned true for given.* variable")
		}

		// Negative guard: mixed multi-place variable (header.Authorization + body.auth) must not treat allSigV4AuthVar as true.
		mixedMock := learnRecorded("mock-mixed", 1*time.Second, "POST", "/v1/mixed", `{"auth":"`+recAuth+`"}`, map[string]string{"Authorization": recAuth}, `{"ok":1}`)
		mixedMock.Spec.Variables = models.MockVariables{"auth": {Recorded: recAuth, Use: []string{"header.Authorization", "body.auth"}}}
		dMixed, bad := readDecls(mixedMock)
		if bad != "" || len(dMixed) != 1 {
			t.Fatalf("readDecls mixedMock: bad=%q", bad)
		}
		if allSigV4AuthVar(dMixed[0], dMixed[0].requestPlaces()) {
			t.Fatal("allSigV4AuthVar returned true when variable also uses body.auth")
		}
	})

	t.Run("legacy_sigv4_variable_with_answer_rewrites_response_without_table_binding", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		liveAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(60))
		m := s3Recorded("mock-answer", 1*time.Second, target, recAuth, "20261209T181737Z", 200, `{"auth":"`+recAuth+`"}`)
		m.Spec.HTTPResp.Header["Content-Type"] = "application/json"
		m.Spec.Variables = models.MockVariables{
			"authorization": {Recorded: recAuth, Bind: "header.Authorization", Answer: []string{"body.auth"}},
		}
		db := &varDb{perTest: []*models.Mock{m}}
		h := newHTTP()
		ok, stub, diag := matchVarWithFlakyHeaders(t, h, db, s3Live(target, liveAuth, "20261209T181739Z"))
		if !ok || stub == nil {
			t.Fatalf("match failed for legacy SigV4 variable with answer: ok=%v diag=%+v", ok, diag)
		}
		if !strings.Contains(stub.Spec.HTTPResp.Body, liveAuth) {
			t.Fatalf("expected response body to carry live SigV4 header %q, got %q", liveAuth, stub.Spec.HTTPResp.Body)
		}
	})
}

// TestLearnDoesNotBindSigV4Authorization verifies that the learn step never
// writes a Spec.Variables binding/use onto an AWS SigV4 Authorization header
// (even when 2+ identical S3 calls share one second or header.authorization is
// declared noise in keploy.yml), while preserving variable learning for Bearer
// Authorization tokens.
func TestLearnDoesNotBindSigV4Authorization(t *testing.T) {
	const (
		signedHdrs = "host;x-amz-content-sha256;x-amz-date"
		target     = "/keploy-k8s-mocks/?location="
		errXML     = `<Error><Code>NoSuchBucket</Code></Error>`
	)

	t.Run("repeated_s3_calls_in_one_test_learn_no_authorization_variable", func(t *testing.T) {
		h, n, opts := learnOn(t)
		recAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(1))
		recs := func() []*models.Mock {
			return []*models.Mock{
				s3Recorded("mock-1", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML),
				s3Recorded("mock-2", 1*time.Second+10*time.Millisecond, target, recAuth, "20261209T181737Z", 404, errXML),
				s3Recorded("mock-3", 1*time.Second+20*time.Millisecond, target, recAuth, "20261209T181737Z", 404, errXML),
			}
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		initRecs := recs()
		db := &learnDb{perTest: initRecs, staged: initRecs}

		liveF := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(2))
		for i := 0; i < 3; i++ {
			served, miss, err := h.learnMatch(ctx, s3Live(target, liveF, "20261209T181738Z"), db, n, opts)
			if err != nil || miss != nil || served == nil {
				t.Fatalf("round F call %d failed: served=%v miss=%+v err=%v", i+1, served, miss, err)
			}
		}
		tr.End()
		for _, cm := range db.consumed {
			if len(cm.Spec.Learned()) != 0 || len(cm.Spec.LearnedBinds()) != 0 {
				t.Fatalf("mock %s unexpectedly recorded learned vars=%+v binds=%+v on SigV4 call", cm.Name, cm.Spec.Learned(), cm.Spec.LearnedBinds())
			}
		}
		for _, lm := range learnedOnto(recs(), db.consumed) {
			if len(lm.Spec.Variables) != 0 {
				t.Fatalf("mock %s unexpectedly learned variables %+v on SigV4 call", lm.Name, lm.Spec.Variables)
			}
		}
	})

	t.Run("declared_authorization_noise_skips_sigv4_variable_learning_but_keeps_bearer", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		h := newHTTP()
		opts := models.OutgoingOptions{
			NoiseConfig: map[string]map[string][]string{
				"header": {"authorization": {}},
			},
		}
		n := h.newLearnNoise(opts, nil, nil)

		// 1. Two identical S3 SigV4 calls with header.authorization declared
		// noise: Declares() must return false for SigV4 so declaredPlan never
		// binds header.Authorization as a variable.
		recAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(1))
		s3Recs := func() []*models.Mock {
			return []*models.Mock{
				s3Recorded("mock-s3-1", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML),
				s3Recorded("mock-s3-2", 1*time.Second+10*time.Millisecond, target, recAuth, "20261209T181737Z", 404, errXML),
			}
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		initS3 := s3Recs()
		db := &learnDb{perTest: initS3, staged: initS3}

		liveF := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(2))
		for i := 0; i < 2; i++ {
			served, miss, err := h.learnMatch(ctx, s3Live(target, liveF, "20261209T181738Z"), db, n, opts)
			if err != nil || miss != nil || served == nil {
				t.Fatalf("declared-noise S3 call %d failed: served=%v miss=%+v err=%v", i+1, served, miss, err)
			}
		}
		tr.End()
		for _, cm := range db.consumed {
			if len(cm.Spec.Learned()) != 0 || len(cm.Spec.LearnedBinds()) != 0 {
				t.Fatalf("mock %s recorded learned vars=%+v binds=%+v under declared noise", cm.Name, cm.Spec.Learned(), cm.Spec.LearnedBinds())
			}
		}
		for _, lm := range learnedOnto(s3Recs(), db.consumed) {
			if len(lm.Spec.Variables) != 0 {
				t.Fatalf("mock %s learned unexpected SigV4 variable under declared noise: %+v", lm.Name, lm.Spec.Variables)
			}
		}

		// 2. Companion Bearer token with the same header.authorization declared
		// noise: Declares() must still return true so Bearer token variables
		// keep learning as before.
		const recTok = "tok-rec-987654321"
		const fTok = "tok-f-123456789"
		bRecs := func() []*models.Mock {
			return []*models.Mock{
				learnRecorded("mock-b-login", 1*time.Second, "POST", "/v1/login", `{"token":"`+recTok+`"}`, nil, `{"token":"`+recTok+`"}`),
				learnRecorded("mock-b-me", 2*time.Second, "GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + recTok}, `{"ok":true}`),
			}
		}

		tr2 := learn.NewTracker()
		tr2.Begin()
		ctx2 := learn.WithTracker(context.Background(), tr2)
		initB := bRecs()
		db2 := &learnDb{perTest: initB, staged: initB}
		if served, miss, err := h.learnMatch(ctx2, live("POST", "/v1/login", `{"token":"`+fTok+`"}`, nil), db2, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("bearer login failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx2, live("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer " + fTok}), db2, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("bearer /v1/me failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr2.End()
		learnedMe := learnedOnto(bRecs(), db2.consumed)[1]
		if len(learnedMe.Spec.Variables) == 0 {
			t.Fatalf("expected Bearer Authorization variable to be learned under declared noise, got none")
		}
	})

	t.Run("learnPlan_skips_sigv4_authorization_variable_directly", func(t *testing.T) {
		recAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(1))
		liveAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(2))
		m := s3Recorded("mock-direct", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		tr := learn.NewTracker()
		tr.Begin()
		defer tr.End()
		learned := []learn.Learned{{
			Kind:     learn.KindVariable,
			Recorded: learn.Leaf{Path: "header.authorization", Noise: "header.authorization", Type: learn.String, Value: recAuth},
			Live:     learn.Leaf{Path: "header.authorization", Noise: "header.authorization", Type: learn.String, Value: liveAuth},
			From: learn.Place{
				Mock:  "mock-earlier",
				Side:  learn.Request,
				Path:  "header.authorization",
				Var:   "header.Authorization",
				Live:  liveAuth,
				Whole: true,
				Own:   true,
			},
		}}
		plan, why := learnPlan(tr, 1, m, learn.Shape{Fixed: map[string]string{}}, true, learned, nil, nil)
		if why != "" {
			t.Fatalf("learnPlan returned unexpected why: %s", why)
		}
		if len(plan.vars) != 0 || len(plan.binds) != 0 {
			t.Fatalf("learnPlan unexpectedly emitted variables for SigV4 Authorization: vars=%+v binds=%+v", plan.vars, plan.binds)
		}
	})

	t.Run("httpKnown_declares_skips_sigv4_directly_while_keeping_bearer", func(t *testing.T) {
		h := newHTTP()
		opts := models.OutgoingOptions{
			NoiseConfig: map[string]map[string][]string{
				"header": {"authorization": {}},
			},
		}
		n := h.newLearnNoise(opts, nil, nil)
		recAuth := sigV4("minioadmin", "20261209", "us-east-1", "s3", signedHdrs, sig(1))
		m := s3Recorded("mock-decl", 1*time.Second, target, recAuth, "20261209T181737Z", 404, errXML)
		k := n.knownAsRecorded(m).(httpKnown)

		sigLeaf := learn.Leaf{Path: "header.authorization", Noise: "header.authorization", Type: learn.String, Value: recAuth}
		if k.Declares(sigLeaf) {
			t.Fatal("httpKnown.Declares unexpectedly returned true for SigV4 Authorization leaf")
		}
		bearerLeaf := learn.Leaf{Path: "header.authorization", Noise: "header.authorization", Type: learn.String, Value: "Bearer tok-live-123456"}
		if !k.Declares(bearerLeaf) {
			t.Fatal("httpKnown.Declares unexpectedly returned false for Bearer Authorization leaf under declared noise")
		}
	})
}
