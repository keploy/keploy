package learn

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestUseTokenSteps(t *testing.T) {
	recID := "da553fcf-ce8e-4034-88a7-9d7717ec83ee"
	liveID := "11111111-2222-3333-4444-555555555555"

	for _, tc := range []struct {
		name     string
		recLeaf  string
		liveLeaf string
		srcRec   string
		srcLive  string
		want     string
		wantOK   bool
	}{
		{
			name:     "s3_dedup_archive_prefix",
			recLeaf:  "keploy.io/dedup-archive/" + recID + "/",
			liveLeaf: "keploy.io/dedup-archive/" + liveID + "/",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "|urltoken.3",
			wantOK:   true,
		},
		{
			name:     "s3_code_coverage_prefix",
			recLeaf:  "cc/" + recID + "/",
			liveLeaf: "cc/" + liveID + "/",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "|urltoken.1",
			wantOK:   true,
		},
		{
			name:     "bearer_token_in_header",
			recLeaf:  "Bearer tok-A",
			liveLeaf: "Bearer tok-B",
			srcRec:   "tok-A",
			srcLive:  "tok-B",
			want:     "|token.1",
			wantOK:   true,
		},
		{
			name:     "mutated_surrounding_prefix_refused",
			recLeaf:  "keploy.io/dedup-archive/" + recID + "/",
			liveLeaf: "other.io/dedup-archive/" + liveID + "/",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "",
			wantOK:   false,
		},
		{
			name:     "two_changes_in_one_leaf_refused",
			recLeaf:  "a/" + recID + "/v1",
			liveLeaf: "a/" + liveID + "/v2",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "",
			wantOK:   false,
		},
		{
			name:     "glued_with_dash_isolated_as_word",
			recLeaf:  "doc-7c9e6679",
			liveLeaf: "doc-1b4e28ba",
			srcRec:   "7c9e6679",
			srcLive:  "1b4e28ba",
			want:     "#1",
			wantOK:   true,
		},
		{
			name:     "service_account_email_object_id_word",
			recLeaf:  "sa-6b1d3fc70384262134d3b3d8@keploy.io.svc",
			liveLeaf: "sa-6b1d408315dfd6a4e9511f9e@keploy.io.svc",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "#1",
			wantOK:   true,
		},
		{
			name:     "percent_encoded_prefix_word_after_escape",
			recLeaf:  "keploy.io%2F6b1d3fc70384262134d3b3d8-keys%2F",
			liveLeaf: "keploy.io%2F6b1d408315dfd6a4e9511f9e-keys%2F",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "|pct#2",
			wantOK:   true,
		},
		{
			name:     "glued_mid_word_without_delimiter_refused",
			recLeaf:  "sa6b1d3fc70384262134d3b3d8@keploy.io.svc",
			liveLeaf: "sa6b1d408315dfd6a4e9511f9e@keploy.io.svc",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "multi_word_uuid_glued_with_dash_isolated_as_uuid",
			recLeaf:  "ci-api-" + recID + "-a1b2c3d4",
			liveLeaf: "ci-api-" + liveID + "-a1b2c3d4",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "|uuid.0",
			wantOK:   true,
		},
		{
			name:     "percent_encoded_uuid_glued_with_dash_isolated_as_pct_uuid",
			recLeaf:  "keploy.io%2F" + recID + "-a1b2c3d4%2F",
			liveLeaf: "keploy.io%2F" + liveID + "-a1b2c3d4%2F",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "|pct|uuid.0",
			wantOK:   true,
		},
		{
			name:     "uuid_glued_mid_word_without_delimiter_refused",
			recLeaf:  "app" + recID,
			liveLeaf: "app" + liveID,
			srcRec:   recID,
			srcLive:  liveID,
			want:     "",
			wantOK:   false,
		},
		{
			name:     "mutated_surrounding_uuid_prefix_refused",
			recLeaf:  "ci-api-" + recID + "-a1b2c3d4",
			liveLeaf: "ci-ui-" + liveID + "-a1b2c3d4",
			srcRec:   recID,
			srcLive:  liveID,
			want:     "",
			wantOK:   false,
		},
		{
			name:     "multi_word_non_uuid_glued_with_dash_refused",
			recLeaf:  "app-part1-part2-tail",
			liveLeaf: "app-part3-part4-tail",
			srcRec:   "part1-part2",
			srcLive:  "part3-part4",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "random_base64_token_glued_with_dash_refused",
			recLeaf:  "key-AbCdEfGhIjKlMnOpQrStUvWxYz012345",
			liveLeaf: "key-ZyXwVuTsRqPoNmLkJiHgFeDcBa987654",
			srcRec:   "AbCdEfGhIjKlMnOpQrStUvWxYz012345",
			srcLive:  "ZyXwVuTsRqPoNmLkJiHgFeDcBa987654",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "mutated_surrounding_email_prefix_refused",
			recLeaf:  "sa-6b1d3fc70384262134d3b3d8@keploy.io.svc",
			liveLeaf: "bot-6b1d408315dfd6a4e9511f9e@keploy.io.svc",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "mutated_surrounding_delimiter_refused",
			recLeaf:  "sa-6b1d3fc70384262134d3b3d8@keploy.io.svc",
			liveLeaf: "sa_6b1d408315dfd6a4e9511f9e@keploy.io.svc",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "two_changed_occurrences_in_one_leaf_refused",
			recLeaf:  "sa-6b1d3fc70384262134d3b3d8/6b1d3fc70384262134d3b3d8",
			liveLeaf: "sa-6b1d408315dfd6a4e9511f9e/6b1d408315dfd6a4e9511f9e",
			srcRec:   "6b1d3fc70384262134d3b3d8",
			srcLive:  "6b1d408315dfd6a4e9511f9e",
			want:     "",
			wantOK:   false,
		},
		{
			name:     "whole_equal_returns_false",
			recLeaf:  recID,
			liveLeaf: liveID,
			srcRec:   recID,
			srcLive:  liveID,
			want:     "",
			wantOK:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := useTokenSteps(tc.recLeaf, tc.liveLeaf, tc.srcRec, tc.srcLive)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("useTokenSteps(%q, %q, %q, %q) = (%q, %v); want (%q, %v)",
					tc.recLeaf, tc.liveLeaf, tc.srcRec, tc.srcLive, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestAppearedInUseStepsRankingAndGuards(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	recID := "da553fcf-ce8e-4034-88a7-9d7717ec83ee"
	liveID := "11111111-2222-3333-4444-555555555555"
	recPrefix := "cc/" + recID + "/"
	livePrefix := "cc/" + liveID + "/"
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	t.Run("own_call_beats_run_call_and_answer", func(t *testing.T) {
		dc := NewDriftCache()
		served := []Earlier{
			{Mock: "mock-ans", At: at, Own: true, Seen: []Seen{{Side: Response, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}},
			{Mock: "mock-run", At: at, Run: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}},
			{Mock: "mock-own", At: at, Own: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}},
		}
		p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), served, nil, nil, nil)
		if !ok || p.Mock != "mock-own" || p.UseSteps != "|urltoken.1" {
			t.Fatalf("got (%+v, %v); want mock-own with UseSteps=|urltoken.1", p, ok)
		}
		bindAt, bindLive, bindable := p.BindAt()
		if !bindable || bindAt != "body.appId" || bindLive != liveID {
			t.Fatalf("BindAt() = (%q, %q, %v); want (body.appId, %q, true)", bindAt, bindLive, bindable, liveID)
		}
	})

	t.Run("run_variable_use_is_never_bound_as_source", func(t *testing.T) {
		dc := NewDriftCache()
		served := []Earlier{
			{Mock: "mock-run-bind", At: at, Run: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}},
			{Mock: "mock-own-use", At: at, Own: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId", Name: "run-appId"}}},
		}
		p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), served, nil, nil, nil)
		if !ok || p.Mock != "mock-run-bind" || p.UseSteps != "|urltoken.1" {
			t.Fatalf("got (%+v, %v); want mock-run-bind (skipping run-variable use mock-own-use)", p, ok)
		}
	})

	t.Run("run_call_beats_client_and_client_beats_answer", func(t *testing.T) {
		dc := NewDriftCache()
		client := Earlier{Mock: "test-req", At: at, incoming: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}}
		runCall := Earlier{Mock: "mock-run", At: at, Run: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}}
		ans := Earlier{Mock: "mock-ans", At: at, Own: true, Seen: []Seen{{Side: Response, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}}

		p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), []Earlier{ans, client, runCall}, nil, nil, nil)
		if !ok || p.Mock != "mock-run" || p.UseSteps != "|urltoken.1" {
			t.Fatalf("run vs client: got (%+v, %v); want mock-run with UseSteps=|urltoken.1", p, ok)
		}
		p2, ok2 := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), []Earlier{ans, client}, nil, nil, nil)
		if !ok2 || p2.Mock != "test-req" || !p2.Client || p2.UseSteps != "|urltoken.1" {
			t.Fatalf("client vs answer: got (%+v, %v); want test-req (Client=true) with UseSteps=|urltoken.1", p2, ok2)
		}
	})

	t.Run("named_marks_subleaf_and_used_for_token_steps", func(t *testing.T) {
		dc := NewDriftCache()
		// 1. Named leaves sub-leaf Use places unnamed whole (Seen.Name == "")
		// while marking Seen.SubLeaf and Seen.Used so whole-leaf binds never overlap them.
		s3First := Earlier{
			Mock: "mock-s3-1",
			At:   at.Add(time.Second),
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "url.query.prefix", Type: String, Value: recPrefix}, Live: livePrefix, Place: "url.query.prefix"}},
		}
		namedOwn := Named(s3First, models.MockVariables{
			"appId": {Recorded: recID, Use: []string{"url.query.prefix|urltoken.1"}},
		}, nil)
		if namedOwn.Seen[0].Name != "" || !namedOwn.Seen[0].SubLeaf || !namedOwn.Seen[0].Used {
			t.Fatalf("Named own sub-leaf = %+v; want Name=\"\" SubLeaf=true Used=true", namedOwn.Seen[0])
		}
		namedRun := Named(s3First, models.MockVariables{
			"run-appId": {Recorded: recID, Use: []string{"url.query.prefix|urltoken.1"}},
		}, nil)
		if namedRun.Seen[0].Name != "" || !namedRun.Seen[0].SubLeaf || !namedRun.Seen[0].Used {
			t.Fatalf("Named run sub-leaf = %+v; want Name=\"\" SubLeaf=true Used=true", namedRun.Seen[0])
		}

		// 2. A second call with the same prefix skips SubLeaf mock-s3-1 and resolves to mock-create.
		create := Earlier{
			Mock: "mock-create",
			At:   at,
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}},
		}
		p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(2*time.Second), []Earlier{create, namedOwn}, nil, nil, nil)
		if !ok || p.Mock != "mock-create" || p.UseSteps != "|urltoken.1" {
			t.Fatalf("repeated prefix call got (%+v, %v); want mock-create with UseSteps=|urltoken.1 (skipping SubLeaf mock-s3-1)", p, ok)
		}

		// 3. Cross-test run-variable sub-leaf use is also skipped in favor of run bind source.
		runCreate := Earlier{
			Mock: "mock-run-create",
			At:   at,
			Run:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}},
		}
		pRun, okRun := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(2*time.Second), []Earlier{runCreate, namedRun}, nil, nil, nil)
		if !okRun || pRun.Mock != "mock-run-create" || pRun.UseSteps != "|urltoken.1" {
			t.Fatalf("repeated run-var prefix call got (%+v, %v); want mock-run-create with UseSteps=|urltoken.1", pRun, okRun)
		}

		// 4. An outgoing call that already USED a client-bound variable whole (mock-openbao)
		// is marked Used=true (SubLeaf=false) so a later S3 prefix call skips it for UseSteps
		// and binds to the client request instead of adding an overlapping Bind on top of
		// mock-openbao's Use, while whole matches still keep upstream placeRank behavior.
		clientReq := Earlier{
			Mock:     "test case get-app",
			At:       at,
			incoming: true,
			Seen:     []Seen{{Side: Request, Leaf: Leaf{Path: "url.path.3", Type: String, Value: recID}, Live: liveID, Place: "url.path[3]"}},
		}
		openbaoUse := Named(Earlier{
			Mock: "mock-openbao",
			At:   at.Add(time.Second),
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "url.path.7", Type: String, Value: recID}, Live: liveID, Place: "url.path[7]"}},
		}, models.MockVariables{
			"path3": {Recorded: recID, Use: []string{"url.path[7]"}},
		}, nil)
		if openbaoUse.Seen[0].Name != "path3" || openbaoUse.Seen[0].SubLeaf || !openbaoUse.Seen[0].Used {
			t.Fatalf("Named whole Use = %+v; want Name=path3 SubLeaf=false Used=true", openbaoUse.Seen[0])
		}
		pClient, okClient := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(2*time.Second), []Earlier{clientReq, openbaoUse}, nil, nil, nil)
		if !okClient || pClient.Mock != "test case get-app" || !pClient.Client || pClient.UseSteps != "|urltoken.1" {
			t.Fatalf("S3 after whole-Use call got (%+v, %v); want client test case with UseSteps=|urltoken.1 (skipping Used mock-openbao)", pClient, okClient)
		}

		// 5. An unrelated token flowing from a SubLeaf/Used leaf stays visible as an unbindable source
		// (never dropped so Classify cannot silently learn it as noise).
		recCSRF := "csrf-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee"
		liveCSRF := "csrf-99998888-7777-6666-5555-444444444444"
		cookieCall := Named(Earlier{
			Mock: "mock-cookie",
			At:   at.Add(time.Second),
			Own:  true,
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: "header.cookie", Type: String, Value: "sid=" + recID + "; csrf=" + recCSRF},
				Live:  "sid=" + liveID + "; csrf=" + liveCSRF,
				Place: "header.cookie",
			}},
		}, models.MockVariables{
			"sid": {Recorded: recID, Use: []string{"header.cookie|token.1"}},
		}, nil)
		if !cookieCall.Seen[0].SubLeaf || !cookieCall.Seen[0].Used {
			t.Fatalf("expected cookieCall SubLeaf=true Used=true, got %+v", cookieCall.Seen[0])
		}
		pCSRF, okCSRF := appearedIn(dc, dc.of(recCSRF, liveCSRF), at.Add(2*time.Second), []Earlier{cookieCall}, nil, nil, nil)
		if !okCSRF || pCSRF.Mock != "mock-cookie" || pCSRF.Whole || pCSRF.UseSteps != "" {
			t.Fatalf("unrelated token from SubLeaf/Used leaf got (%+v, %v); want unbindable mock-cookie (!Whole, UseSteps=\"\")", pCSRF, okCSRF)
		}
	})

	t.Run("named_word_address_marks_subleaf", func(t *testing.T) {
		dc := NewDriftCache()
		// Word-address binds (#0) and uses (#1) must set Seen.SubLeaf=true while
		// leaving Seen.Name=="" so a later whole match never adds an overlapping
		// whole-leaf bind on top of the word-level address.
		mongoWordBind := Named(Earlier{
			Mock: "mock-mongo-word",
			At:   at,
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.docs.msgs.0.appId", Type: String, Value: recID}, Live: liveID, Place: "body.docs.msgs.0.appId"}},
		}, models.MockVariables{
			"appId0": {Recorded: "da553fcf", Bind: "body.docs.msgs.0.appId#0"},
		}, nil)
		if mongoWordBind.Seen[0].Name != "" || !mongoWordBind.Seen[0].SubLeaf || mongoWordBind.Seen[0].Used {
			t.Fatalf("Named word Bind = %+v; want Name=\"\" SubLeaf=true Used=false", mongoWordBind.Seen[0])
		}
		wordUse := Named(Earlier{
			Mock: "mock-word-use",
			At:   at,
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.name", Type: String, Value: "e2e-alpha"}, Live: "e2e-beta", Place: "body.name"}},
		}, models.MockVariables{
			"name1": {Recorded: "alpha", Use: []string{"body.name#1"}},
		}, nil)
		if wordUse.Seen[0].Name != "" || !wordUse.Seen[0].SubLeaf || !wordUse.Seen[0].Used {
			t.Fatalf("Named word Use = %+v; want Name=\"\" SubLeaf=true Used=true", wordUse.Seen[0])
		}

		// A later call sending recID whole skips word-bound mock-mongo-word and
		// resolves cleanly to the whole-bound client request instead of overlapping #0.
		clientWhole := Earlier{
			Mock:     "test case get-app",
			At:       at.Add(time.Second),
			incoming: true,
			Seen:     []Seen{{Side: Request, Leaf: Leaf{Path: "url.path.3", Type: String, Value: recID}, Live: liveID, Place: "url.path[3]"}},
		}
		p, ok := appearedIn(dc, dc.of(recID, liveID), at.Add(2*time.Second), []Earlier{mongoWordBind, clientWhole}, nil, nil, nil)
		if !ok || p.Mock != "test case get-app" || !p.Client || !p.Whole {
			t.Fatalf("whole match after word-bound mock got (%+v, %v); want client test case (skipping SubLeaf word bind)", p, ok)
		}
	})

	t.Run("subleaf_whole_only_source_returns_no_place_rank", func(t *testing.T) {
		dc := NewDriftCache()
		onlySubLeaf := Named(Earlier{
			Mock: "mock-s3-1",
			At:   at,
			Own:  true,
			Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "url.query.prefix", Type: String, Value: recPrefix}, Live: livePrefix, Place: "url.query.prefix"}},
		}, models.MockVariables{
			"appId": {Recorded: recID, Use: []string{"url.query.prefix|urltoken.1"}},
		}, nil)
		if got := placeRank(onlySubLeaf, onlySubLeaf.Seen[0], true); got != noPlaceRank {
			t.Fatalf("placeRank(SubLeaf, whole=true) = %d; want noPlaceRank (%d)", got, noPlaceRank)
		}
		if p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), []Earlier{onlySubLeaf}, nil, nil, nil); ok {
			t.Fatalf("appearedIn with SubLeaf as only whole source = (%+v, true); want (_, false)", p)
		}
	})

	t.Run("whole_match_still_beats_use_steps", func(t *testing.T) {
		dc := NewDriftCache()
		served := []Earlier{
			{Mock: "mock-id", At: at, Own: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.appId", Type: String, Value: recID}, Live: liveID, Place: "body.appId"}}},
			{Mock: "mock-whole", At: at, Own: true, Seen: []Seen{{Side: Request, Leaf: Leaf{Path: "body.prefix", Type: String, Value: recPrefix}, Live: livePrefix, Place: "body.prefix"}}},
		}
		p, ok := appearedIn(dc, dc.of(recPrefix, livePrefix), at.Add(time.Second), served, nil, nil, nil)
		if !ok || p.Mock != "mock-whole" || !p.Whole || p.UseSteps != "" {
			t.Fatalf("got (%+v, %v); want mock-whole whole match", p, ok)
		}
	})
}

// TestRandomTokenSubWordsPrunedInClassify proves that a whole-leaf opaque
// random token with a shared literal prefix (such as "kep_<43-char-base64url>")
// does not trigger false 1-char word collisions against unrelated earlier mocks
// in ClassifyFollowing/ClassifyIn, while a genuine whole-token copy still binds
// as KindVariable (or refuses if from an earlier test).
func TestRandomTokenSubWordsPrunedInClassify(t *testing.T) {
	recTok := "kep_a-9Qx7Lm2Np4Rs8Tv0Wz3Yc6Bh1Dj5Fk8Gn2Jq4Mr7Pt"
	liveTok := "kep_Z-3Km8Pq1Sw5Vx9Yb2Ce6Fh0Jn4Lr7Nu1Qx5Tz8Wc2Ef"
	if !randomToken(recTok, liveTok) {
		t.Fatalf("precondition: randomToken(%q, %q) = false", recTok, liveTok)
	}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	t.Run("chance_one_char_subword_in_earlier_test_learns_as_noise", func(t *testing.T) {
		dc := NewDriftCache()
		earlier := []Earlier{{
			Mock: "mock-prev-test",
			At:   at.Add(-time.Second),
			Run:  true,
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: "body.data.token", Type: String, Value: "a"},
				Live:  "a",
				Place: "body.data.token",
			}},
		}}
		liveShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: liveTok}}}
		recShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: recTok}}}
		got := ClassifyIn(dc, []string{"body.data.token"}, liveShape, recShape, at, earlier, nil, nil, nil)
		if len(got) != 1 || got[0].Kind != KindNoise {
			t.Fatalf("ClassifyIn = %+v; want KindNoise (no 1-char sub-word false collision)", got)
		}
	})

	t.Run("real_whole_token_copy_still_binds_as_variable", func(t *testing.T) {
		dc := NewDriftCache()
		earlier := []Earlier{{
			Mock: "mock-mint",
			At:   at.Add(-time.Second),
			Own:  true,
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: "body.token", Type: String, Value: recTok},
				Live:  liveTok,
				Place: "body.token",
			}},
		}}
		liveShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: liveTok}}}
		recShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: recTok}}}
		got := ClassifyIn(dc, []string{"body.data.token"}, liveShape, recShape, at, earlier, nil, nil, nil)
		if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "mock-mint" || !got[0].From.Whole {
			t.Fatalf("ClassifyIn whole copy = %+v; want KindVariable whole from mock-mint", got)
		}
	})

	t.Run("chance_one_to_three_char_subwords_pruned_on_both_sides", func(t *testing.T) {
		rec3 := "kep_Ab3-9Qx7Lm2Np4Rs8Tv0Wz3Yc6Bh1Dj5Fk8Gn2Jq4Mr"
		live3 := "kep_Zy7-3Km8Pq1Sw5Vx9Yb2Ce6Fh0Jn4Lr7Nu1Qx5Tz8Wc"
		if !randomToken(rec3, live3) {
			t.Fatalf("precondition: randomToken(%q, %q) = false", rec3, live3)
		}
		for _, tc := range []struct {
			name string
			rec  string
			live string
			raw  Raw
		}{
			{
				name: "one_char_rec_side",
				rec:  recTok,
				live: liveTok,
				raw:  Raw{rRead: true, mock: "mock-raw-chance", at: at.Add(-time.Second), served: false, rText: `{"x":"a"}`},
			},
			{
				name: "three_char_rec_side",
				rec:  rec3,
				live: live3,
				raw:  Raw{rRead: true, mock: "mock-raw-chance-rec3", at: at.Add(-time.Second), served: false, rText: `{"x":"Ab3"}`},
			},
			{
				name: "three_char_live_side",
				rec:  rec3,
				live: live3,
				raw:  Raw{rRead: true, mock: "mock-raw-chance-live3", at: at.Add(-time.Second), served: false, rText: `{"x":"Zy7"}`},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dc := NewDriftCache()
				liveShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: tc.live}}}
				recShape := Shape{Leaves: map[string]Leaf{"body.data.token": {Path: "body.data.token", Type: String, Value: tc.rec}}}
				got := ClassifyIn(dc, []string{"body.data.token"}, liveShape, recShape, at, nil, []Raw{tc.raw}, nil, nil)
				if len(got) != 1 || got[0].Kind != KindNoise {
					t.Fatalf("%s: ClassifyIn = %+v; want KindNoise (1-3 char chance sub-word pruned)", tc.name, got)
				}
			})
		}
	})

	t.Run("asymmetric_piece_with_one_long_side_preserved", func(t *testing.T) {
		// Equal-length base64url tokens where the first delimiter-split piece
		// is 3 chars on the recorded side ("abc") and 4 chars on the live side
		// ("abcd"): pruneRandomTokenSubWords must retain the piece whenever
		// either side is > randomTokenChanceMaxLen (||, not &&).
		recAsym := "kep_abc-9Qx7Lm2Np4Rs8Tv0Wz3Yc6Bh1Dj5Fk8Gn2Jq4Mr7"
		liveAsym := "kep_abcd-3Km8Pq1Sw5Vx9Yb2Ce6Fh0Jn4Lr7Nu1Qx5Tz8Wc"
		if !randomToken(recAsym, liveAsym) {
			t.Fatalf("precondition: randomToken(%q, %q) = false", recAsym, liveAsym)
		}
		dc := NewDriftCache()
		d := dc.of(recAsym, liveAsym)
		found := false
		for _, p := range d.pieces {
			if p.rec == "abc" && p.live == "abcd" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("dc.of(%q, %q).pieces = %+v; want asymmetric piece {abc abcd} preserved", recAsym, liveAsym, d.pieces)
		}
	})

	t.Run("structured_composite_integer_ids_preserved_against_unserved_raw", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			rec   string
			live  string
			rText string
		}{
			{
				name:  "eight_digit_order_id_with_random_suffix",
				rec:   "ord_48213377_Xk9qPz2LmWv7",
				live:  "ord_71122334_Bt4nRw8YhJc3",
				rText: `{"id":48213377}`,
			},
			{
				name:  "two_eight_digit_ids_around_literal_word",
				rec:   "acct-48213377-user-55102938",
				live:  "acct-71122334-user-90817263",
				rText: `{"acct":"48213377","user":"55102938"}`,
			},
			{
				name:  "four_digit_invoice_id_with_random_suffix",
				rec:   "inv_4821_Xk9qPz2LmWv7Qa",
				live:  "inv_7112_Bt4nRw8YhJc3Zr",
				rText: `{"insertId":4821}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dc := NewDriftCache()
				raw := []Raw{{
					rRead:  true,
					mock:   "mock-raw",
					at:     at.Add(-time.Second),
					served: false,
					rText:  tc.rText,
				}}
				liveShape := Shape{Leaves: map[string]Leaf{"body.ref": {Path: "body.ref", Type: String, Value: tc.live}}}
				recShape := Shape{Leaves: map[string]Leaf{"body.ref": {Path: "body.ref", Type: String, Value: tc.rec}}}
				got := ClassifyIn(dc, []string{"body.ref"}, liveShape, recShape, at, nil, raw, nil, nil)
				if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "mock-raw" || got[0].From.Whole {
					t.Fatalf("%s vs unserved raw = %+v; want unbindable KindVariable from mock-raw (never KindNoise)", tc.name, got)
				}
			})
		}
	})

	t.Run("prefixed_hex_id_not_pruned_fails_closed_against_raw_mock", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			rec    string
			live   string
			rText  string
			served bool
		}{
			{
				name:   "contiguous_32_hex",
				rec:    "REF-7c9e6679742540de944be07fc1f90ae7",
				live:   "REF-1b4e28ba2fa111d2883f0016d3cca427",
				rText:  `{"id":"7c9e6679742540de944be07fc1f90ae7"}`,
				served: true,
			},
			{
				name:   "grouped_4_hex",
				rec:    "REF-7c9e-6679-7425-40de-944b",
				live:   "REF-1b4e-28ba-2fa1-11d2-883f",
				rText:  `{"id":"7c9e"}`,
				served: false,
			},
			{
				name:   "grouped_2_hex_exercises_hexOnly_guard",
				rec:    "MAC-7c-9e-66-79-74-25-40-de",
				live:   "MAC-1b-4e-28-ba-2f-a1-11-d2",
				rText:  `{"id":"7c"}`,
				served: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if !randomToken(tc.rec, tc.live) {
					t.Fatalf("precondition: randomToken(%q, %q) = false", tc.rec, tc.live)
				}
				dc := NewDriftCache()
				raw := []Raw{{
					rRead:  true,
					mock:   "mock-raw-hex",
					at:     at.Add(-time.Second),
					served: tc.served,
					rText:  tc.rText,
				}}
				liveShape := Shape{Leaves: map[string]Leaf{"body.ref": {Path: "body.ref", Type: String, Value: tc.live}}}
				recShape := Shape{Leaves: map[string]Leaf{"body.ref": {Path: "body.ref", Type: String, Value: tc.rec}}}
				got := ClassifyIn(dc, []string{"body.ref"}, liveShape, recShape, at, nil, raw, nil, nil)
				if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "mock-raw-hex" || got[0].From.Whole {
					t.Fatalf("prefixed hex ID %s vs raw mock = %+v; want unbindable KindVariable from mock-raw-hex (not KindNoise)", tc.name, got)
				}
			})
		}
	})

	t.Run("standard_base64_not_wiped_out_fails_closed_against_raw_and_unread_given", func(t *testing.T) {
		dc := NewDriftCache()
		// Every '+'/'/'-separated chunk is 1-2 chars (<= randomTokenChanceMaxLen).
		// Standard base64 tokens are skipped by pruneRandomTokenSubWords (both
		// because idByte does not hold '+'/'/'/'=' whole in lost[2]/gained[2]
		// and because the changed body has no '-' or '_'), so their chunks stay
		// intact and fail closed against raw mocks and unread GivenPlaces.
		recStd := "Ab+C/dE+f/Gh+I/jK+l/Mn+O/pQ+r/St+U/vW+x/Yz+0/12="
		liveStd := "Zy/X+wV/u+Ts/R+qP/o+Nm/L+kJ/i+Hg/F+eD/c+Ba/9+87="
		if !randomToken(recStd, liveStd) {
			t.Fatalf("precondition: randomToken(%q, %q) = false", recStd, liveStd)
		}
		liveShape := Shape{Leaves: map[string]Leaf{"body.sig": {Path: "body.sig", Type: String, Value: liveStd}}}
		recShape := Shape{Leaves: map[string]Leaf{"body.sig": {Path: "body.sig", Type: String, Value: recStd}}}
		// Earlier raw mock holding a sub-word of standard base64 must refuse (not silently wipe lost/gained).
		raw := []Raw{{
			rRead:  true,
			mock:   "mock-raw-b64",
			at:     at.Add(-time.Second),
			served: true,
			rText:  `{"part":"Ab"}`,
		}}
		gotRaw := ClassifyIn(dc, []string{"body.sig"}, liveShape, recShape, at, nil, raw, nil, nil)
		if len(gotRaw) != 1 || gotRaw[0].Kind != KindVariable || gotRaw[0].From.Mock != "mock-raw-b64" || gotRaw[0].From.Whole {
			t.Fatalf("standard base64 vs raw mock = %+v; want unbindable KindVariable from mock-raw-b64 (never fail open)", gotRaw)
		}
		// Unread GivenEarlier must refuse (not execute zero eachChanged iterations).
		unread := func() ([]GivenPlaces, error) {
			return nil, fmt.Errorf("body could not be parsed")
		}
		gotUnread := ClassifyGiven(dc, []string{"body.sig"}, liveShape, recShape, at, nil, nil, nil, nil, unread)
		if len(gotUnread) != 1 || gotUnread[0].Kind != KindUnaccounted {
			t.Fatalf("standard base64 vs unread GivenPlaces = %+v; want KindUnaccounted (never fail open)", gotUnread)
		}
	})

	t.Run("high_entropy_embedded_subword_in_base64url_preserved_against_raw_mock", func(t *testing.T) {
		dc := NewDriftCache()
		recSub := "01J9ZQW3K7M2P5V8X4C6B1N0DF"
		liveSub := "01J9ZRX8N4Q6T2W9Y5D7E3H1KL"
		recComp := "usr_" + recSub + "-9Qx7Lm2Np4Rs8Tv0Wz3Yc"
		liveComp := "usr_" + liveSub + "-3Km8Pq1Sw5Vx9Yb2Ce6Fh"
		if !randomToken(recComp, liveComp) {
			t.Fatalf("precondition: randomToken(%q, %q) = false", recComp, liveComp)
		}
		raw := []Raw{{
			rRead:  true,
			mock:   "mock-raw-ulid",
			at:     at.Add(-time.Second),
			served: true,
			rText:  `{"user_id":"` + recSub + `"}`,
		}}
		liveShape := Shape{Leaves: map[string]Leaf{"body.composite": {Path: "body.composite", Type: String, Value: liveComp}}}
		recShape := Shape{Leaves: map[string]Leaf{"body.composite": {Path: "body.composite", Type: String, Value: recComp}}}
		got := ClassifyIn(dc, []string{"body.composite"}, liveShape, recShape, at, nil, raw, nil, nil)
		if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "mock-raw-ulid" || got[0].From.Whole {
			t.Fatalf("high-entropy embedded sub-word vs raw mock = %+v; want unbindable KindVariable from mock-raw-ulid (preserved >= 4 chars)", got)
		}
	})
}
