package learn

import (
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
			name:     "glued_with_dash_not_isolated",
			recLeaf:  "doc-7c9e6679",
			liveLeaf: "doc-1b4e28ba",
			srcRec:   "7c9e6679",
			srcLive:  "1b4e28ba",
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
