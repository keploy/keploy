package http

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
)

// TestLearnAndReplayEmbeddedWordFromCrossProtocolBind proves that a single-word
// ID minted by an earlier call of another protocol (e.g. a MongoDB insert on
// users minting _id) is learned via Place.UseSteps (#1) when carried inside a
// longer HTTP JSON string ("sa-<oid>@keploy.io.svc") or percent-encoded query
// ("keploy.io%2F<oid>-keys%2F"), replays cleanly with a new ID, and fails
// closed whenever any surrounding byte or the ID itself drifts.
func TestLearnAndReplayEmbeddedWordFromCrossProtocolBind(t *testing.T) {
	const (
		recOID   = "6b1d3fc70384262134d3b3d8"
		liveOID  = "6b1d408315dfd6a4e9511f9e"
		otherOID = "6b1d519926efe7b5fa6220af"
		wrongOID = "6b1d62aa37fff8c60b7331b0"
	)

	t.Run("mongo_insert_id_used_inside_http_body_email", func(t *testing.T) {
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert-user",
			At:   learnAt,
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0._id", Type: learn.String, Value: recOID},
				Live:  liveOID,
				Place: "body.docs.msgs.0._id",
			}},
		})

		recBody := `{"data":{"email":"sa-` + recOID + `@keploy.io.svc","status":"active"}}`
		liveBody := `{"data":{"email":"sa-` + liveOID + `@keploy.io.svc","status":"active"}}`
		recMock := learnRecorded("mock-pat-put", time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
		db := &learnDb{perTest: []*models.Mock{recMock}}
		ctx := learn.WithTracker(context.Background(), tr)

		served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", liveBody, nil), db, n, opts)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("round F learnMatch failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		learned := db.consumed[0].Spec.Learned()
		if len(learned) != 1 {
			t.Fatalf("learned vars = %+v; want 1 variable", learned)
		}
		var varName string
		var mv models.MockVariable
		for k, v := range learned {
			varName, mv = k, v
		}
		if mv.Recorded != recOID || mv.Bind != "" || len(mv.Use) != 1 || mv.Use[0] != "body.data.email#1" {
			t.Fatalf("learned variable %q = %+v; want recorded=%q Use=[body.data.email#1]", varName, mv, recOID)
		}
		binds := db.consumed[0].Spec.LearnedBinds()["mock-mongo-insert-user"]
		if b := binds[varName]; b.Recorded != recOID || b.Bind != "body.docs.msgs.0._id" {
			t.Fatalf("learned bind for %q = %+v; want body.docs.msgs.0._id recorded %q", varName, b, recOID)
		}

		// Replay with a fresh third ObjectID bound to varName: exact surrounding bytes pass.
		t.Setenv(provenswitch.Env, "1")
		replayMock := learnRecorded("mock-pat-put", time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
		replayMock.Spec.Variables = learned
		vdb := &varDb{perTest: []*models.Mock{replayMock}}
		vdb.Variables().Bind(variables.Binding{Name: varName, Value: otherOID, Recorded: recOID, Mock: "mock-mongo-insert-user", Place: "body.docs.msgs.0._id"})
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", `{"data":{"email":"sa-`+otherOID+`@keploy.io.svc","status":"active"}}`, nil)); !ok || m.Name != "mock-pat-put" {
			t.Fatalf("round C replay failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}

		// Negative replay checks: wrong bound OID, mutated prefix, mutated domain must miss.
		for _, tc := range []struct {
			name string
			body string
		}{
			{"wrong_oid", `{"data":{"email":"sa-` + wrongOID + `@keploy.io.svc","status":"active"}}`},
			{"mutated_prefix", `{"data":{"email":"bot-` + otherOID + `@keploy.io.svc","status":"active"}}`},
			{"mutated_domain", `{"data":{"email":"sa-` + otherOID + `@evil.io.svc","status":"active"}}`},
		} {
			negMock := learnRecorded("mock-pat-put", time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
			negMock.Spec.Variables = learned
			negDB := &varDb{perTest: []*models.Mock{negMock}}
			negDB.Variables().Bind(variables.Binding{Name: varName, Value: otherOID, Recorded: recOID, Mock: "mock-mongo-insert-user", Place: "body.docs.msgs.0._id"})
			if ok, m, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", tc.body, nil)); ok {
				t.Errorf("%s: unexpectedly matched %s; want miss", tc.name, m.Name)
			}
		}
	})

	t.Run("mongo_insert_id_used_in_url_path_and_query", func(t *testing.T) {
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert-user",
			At:   learnAt,
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0._id", Type: learn.String, Value: recOID},
				Live:  liveOID,
				Place: "body.docs.msgs.0._id",
			}},
		})

		recGet := learnRecorded("mock-pat-user-meta", time.Second, "GET", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+recOID, "", nil, `{"data":{"keys":[]}}`)
		recQuery := learnRecorded("mock-prefix-list", 2*time.Second, "GET", "/v1/objects?prefix=keploy.io%2F"+recOID+"-keys%2F", "", nil, `{"items":[]}`)
		db := &learnDb{perTest: []*models.Mock{recGet, recQuery}}
		ctx := learn.WithTracker(context.Background(), tr)

		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+liveOID, "", nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F GET path segment failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/objects?prefix=keploy.io%2F"+liveOID+"-keys%2F", "", nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("round F GET percent-encoded query failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		pathVars := db.consumed[0].Spec.Learned()
		queryVars := db.consumed[1].Spec.Learned()
		var pathVarName string
		for k, v := range pathVars {
			pathVarName = k
			if v.Recorded != recOID || len(v.Use) != 1 || v.Use[0] != "url.path[7]" {
				t.Fatalf("path var %q = %+v; want Use=[url.path[7]] recorded %q", k, v, recOID)
			}
		}
		if pathVarName == "" {
			t.Fatalf("expected path variable learned on mock-pat-user-meta, got %+v", pathVars)
		}
		if got := queryVars[pathVarName]; got.Recorded != recOID || len(got.Use) != 1 || got.Use[0] != "url.query.prefix#2" {
			t.Fatalf("query var %q = %+v (all=%+v); want Use=[url.query.prefix#2] recorded %q", pathVarName, got, queryVars, recOID)
		}

		// Replay both with a third ObjectID.
		t.Setenv(provenswitch.Env, "1")
		replayGet := learnRecorded("mock-pat-user-meta", time.Second, "GET", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+recOID, "", nil, `{"data":{"keys":[]}}`)
		replayGet.Spec.Variables = pathVars
		replayQuery := learnRecorded("mock-prefix-list", 2*time.Second, "GET", "/v1/objects?prefix=keploy.io%2F"+recOID+"-keys%2F", "", nil, `{"items":[]}`)
		replayQuery.Spec.Variables = queryVars
		vdb := &varDb{perTest: []*models.Mock{replayGet, replayQuery}}
		vdb.Variables().Bind(variables.Binding{Name: pathVarName, Value: otherOID, Recorded: recOID, Mock: "mock-mongo-insert-user", Place: "body.docs.msgs.0._id"})

		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("GET", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+otherOID, "", nil)); !ok || m.Name != "mock-pat-user-meta" {
			t.Fatalf("round C GET path replay failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("GET", "/v1/objects?prefix=keploy.io%2F"+otherOID+"-keys%2F", "", nil)); !ok || m.Name != "mock-prefix-list" {
			t.Fatalf("round C GET query replay failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}
	})

	t.Run("mutated_surrounding_email_prefix_refused_in_round_F", func(t *testing.T) {
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert-user",
			At:   learnAt,
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0._id", Type: learn.String, Value: recOID},
				Live:  liveOID,
				Place: "body.docs.msgs.0._id",
			}},
		})

		recBody := `{"data":{"email":"sa-` + recOID + `@keploy.io.svc"}}`
		mutatedLive := `{"data":{"email":"bot-` + liveOID + `@keploy.io.svc"}}`
		db := &learnDb{perTest: []*models.Mock{
			learnRecorded("mock-pat-put", time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`),
		}}
		ctx := learn.WithTracker(context.Background(), tr)

		served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", mutatedLive, nil), db, n, opts)
		if err != nil || served != nil || miss == nil || miss.res.Reason != models.MissRequestChanged || !strings.Contains(miss.res.Why, "inside a longer value") {
			t.Fatalf("mutated surrounding email: served=%v miss=%+v err=%v; want MissRequestChanged inside a longer value", served, miss, err)
		}
	})

	t.Run("mongo_insert_app_uuid_and_user_oid_both_used_in_pat_put", func(t *testing.T) {
		const (
			recAppUUID   = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			liveAppUUID  = "1b4e28ba-2fa1-11d2-883f-0016d3cca427"
			otherAppUUID = "aaaa1111-2222-3333-4444-555555555555"
			wrongAppUUID = "bbbb1111-2222-3333-4444-555555555555"
		)
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert-app",
			At:   learnAt,
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0.appId", Type: learn.String, Value: recAppUUID},
				Live:  liveAppUUID,
				Place: "body.docs.msgs.0.appId",
			}},
		})
		tr.Served(test, learn.Earlier{
			Mock: "mock-mongo-insert-user",
			At:   learnAt.Add(time.Second),
			Own:  true,
			Seen: []learn.Seen{{
				Side:  learn.Request,
				Leaf:  learn.Leaf{Path: "body.docs.msgs.0._id", Type: learn.String, Value: recOID},
				Live:  liveOID,
				Place: "body.docs.msgs.0._id",
			}},
		})

		recBody := `{"data":{"email":"sa-` + recOID + `@keploy.io.svc","name":"ci-api-` + recAppUUID + `-a1b2c3d4","status":"active"}}`
		liveBody := `{"data":{"email":"sa-` + liveOID + `@keploy.io.svc","name":"ci-api-` + liveAppUUID + `-a1b2c3d4","status":"active"}}`
		recMock := learnRecorded("mock-pat-put", 2*time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
		db := &learnDb{perTest: []*models.Mock{recMock}}
		ctx := learn.WithTracker(context.Background(), tr)

		served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", liveBody, nil), db, n, opts)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("round F learnMatch failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		tr.End()

		learned := db.consumed[0].Spec.Learned()
		if len(learned) != 2 {
			t.Fatalf("learned vars = %+v; want 2 variables (appId + _id)", learned)
		}
		var appVar, oidVar string
		for k, v := range learned {
			switch v.Recorded {
			case recAppUUID:
				appVar = k
				if len(v.Use) != 1 || v.Use[0] != "body.data.name|uuid.0" {
					t.Fatalf("app var %q = %+v; want Use=[body.data.name|uuid.0]", k, v)
				}
			case recOID:
				oidVar = k
				if len(v.Use) != 1 || v.Use[0] != "body.data.email#1" {
					t.Fatalf("oid var %q = %+v; want Use=[body.data.email#1]", k, v)
				}
			}
		}
		if appVar == "" || oidVar == "" {
			t.Fatalf("missing expected learned vars: %+v", learned)
		}

		// Replay with fresh third values passes; mutated prefix/suffix/uuid fails closed.
		t.Setenv(provenswitch.Env, "1")
		replayMock := learnRecorded("mock-pat-put", 2*time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
		replayMock.Spec.Variables = learned
		vdb := &varDb{perTest: []*models.Mock{replayMock}}
		vdb.Variables().Bind(variables.Binding{Name: appVar, Value: otherAppUUID, Recorded: recAppUUID, Mock: "mock-mongo-insert-app", Place: "body.docs.msgs.0.appId"})
		vdb.Variables().Bind(variables.Binding{Name: oidVar, Value: otherOID, Recorded: recOID, Mock: "mock-mongo-insert-user", Place: "body.docs.msgs.0._id"})
		goodBody := `{"data":{"email":"sa-` + otherOID + `@keploy.io.svc","name":"ci-api-` + otherAppUUID + `-a1b2c3d4","status":"active"}}`
		if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", goodBody, nil)); !ok || m.Name != "mock-pat-put" {
			t.Fatalf("round C replay failed: ok=%v mock=%v diag=%+v", ok, m, diag)
		}

		for _, tc := range []struct {
			name string
			body string
		}{
			{"wrong_app_uuid", `{"data":{"email":"sa-` + otherOID + `@keploy.io.svc","name":"ci-api-` + wrongAppUUID + `-a1b2c3d4","status":"active"}}`},
			{"mutated_product_prefix", `{"data":{"email":"sa-` + otherOID + `@keploy.io.svc","name":"ci-ui-` + otherAppUUID + `-a1b2c3d4","status":"active"}}`},
			{"mutated_owner_hash", `{"data":{"email":"sa-` + otherOID + `@keploy.io.svc","name":"ci-api-` + otherAppUUID + `-deadbeef","status":"active"}}`},
		} {
			negMock := learnRecorded("mock-pat-put", 2*time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", recBody, nil, `{"data":{"version":1}}`)
			negMock.Spec.Variables = learned
			negDB := &varDb{perTest: []*models.Mock{negMock}}
			negDB.Variables().Bind(variables.Binding{Name: appVar, Value: otherAppUUID, Recorded: recAppUUID, Mock: "mock-mongo-insert-app", Place: "body.docs.msgs.0.appId"})
			negDB.Variables().Bind(variables.Binding{Name: oidVar, Value: otherOID, Recorded: recOID, Mock: "mock-mongo-insert-user", Place: "body.docs.msgs.0._id"})
			if ok, m, _ := matchVarWithFlakyHeaders(t, newHTTP(), negDB, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/k1", tc.body, nil)); ok {
				t.Errorf("%s: unexpectedly matched %s; want miss", tc.name, m.Name)
			}
		}
	})

	t.Run("tied_gets_in_flipped_uuid_sort_order_disambiguated_by_bound_variables", func(t *testing.T) {
		const (
			recK1, liveK1, cK1 = "11111111-1111-4111-8111-111111111111", "99999999-9999-4999-8999-999999999999", "cccccccc-1111-4111-8111-111111111111"
			recK2, liveK2, cK2 = "22222222-2222-4222-8222-222222222222", "00000000-0000-4000-8000-000000000000", "aaaaaaaa-2222-4222-8222-222222222222"
			unboundK           = "ffffffff-ffff-4fff-8fff-ffffffffffff"
		)
		h, n, opts := learnOn(t)
		recs := func() []*models.Mock {
			return []*models.Mock{
				learnRecorded("mock-put-1", 1*time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK1, `{"data":{"_id":"`+recK1+`","name":"k1"}}`, nil, `{"data":{"version":1}}`),
				learnRecorded("mock-put-2", 2*time.Second, "PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK2, `{"data":{"_id":"`+recK2+`","name":"k2"}}`, nil, `{"data":{"version":1}}`),
				learnRecorded("mock-get-1a", 3*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK1, "", nil, `{"data":{"data":{"_id":"`+recK1+`","name":"k1","pass":1}}}`),
				learnRecorded("mock-get-2a", 4*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK2, "", nil, `{"data":{"data":{"_id":"`+recK2+`","name":"k2","pass":1}}}`),
				learnRecorded("mock-get-1b", 5*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK1, "", nil, `{"data":{"data":{"_id":"`+recK1+`","name":"k1","pass":2}}}`),
				learnRecorded("mock-get-2b", 6*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK2, "", nil, `{"data":{"data":{"_id":"`+recK2+`","name":"k2","pass":2}}}`),
			}
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		db := &learnDb{perTest: recs()}

		// Round F: PUT k1, PUT k2, then OpenBao sorted LIST flips order across
		// two repeated list passes -> GET liveK2 before GET liveK1 both times.
		if served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK1, `{"data":{"_id":"`+liveK1+`","name":"k1"}}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("PUT 1 failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK2, `{"data":{"_id":"`+liveK2+`","name":"k2"}}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("PUT 2 failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		// Unbound third UUID must fail closed even when ties exist.
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+unboundK, "", nil), db, n, opts); err != nil || served != nil || miss == nil {
			t.Fatalf("unbound GET unexpectedly matched: served=%v miss=%+v err=%v", served, miss, err)
		}
		// Pass 1 flipped: GET liveK2 -> earliest unconsumed mock-get-2a; GET liveK1 -> mock-get-1a.
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK2, "", nil), db, n, opts); err != nil || miss != nil || served == nil || served.Name != "mock-get-2a" {
			t.Fatalf("pass 1 flipped GET liveK2: served=%v miss=%+v err=%v; want mock-get-2a", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK1, "", nil), db, n, opts); err != nil || miss != nil || served == nil || served.Name != "mock-get-1a" {
			t.Fatalf("pass 1 flipped GET liveK1: served=%v miss=%+v err=%v; want mock-get-1a", served, miss, err)
		}
		// Pass 2 flipped: GET liveK2 -> mock-get-2b; GET liveK1 -> mock-get-1b.
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK2, "", nil), db, n, opts); err != nil || miss != nil || served == nil || served.Name != "mock-get-2b" {
			t.Fatalf("pass 2 flipped GET liveK2: served=%v miss=%+v err=%v; want mock-get-2b", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+liveK1, "", nil), db, n, opts); err != nil || miss != nil || served == nil || served.Name != "mock-get-1b" {
			t.Fatalf("pass 2 flipped GET liveK1: served=%v miss=%+v err=%v; want mock-get-1b", served, miss, err)
		}
		tr.End()

		// Round C replay: PUT cK1, PUT cK2, then two flipped passes must match strictly in order.
		t.Setenv(provenswitch.Env, "1")
		learnedMocks := learnedOnto(recs(), db.consumed)
		vdb := &varDb{perTest: learnedMocks}
		if ok, _, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+cK1, `{"data":{"_id":"`+cK1+`","name":"k1"}}`, nil)); !ok {
			t.Fatalf("round C PUT 1 failed: diag=%+v", diag)
		}
		if ok, _, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("PUT", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+cK2, `{"data":{"_id":"`+cK2+`","name":"k2"}}`, nil)); !ok {
			t.Fatalf("round C PUT 2 failed: diag=%+v", diag)
		}
		for _, want := range []struct {
			key  string
			mock string
		}{
			{cK2, "mock-get-2a"},
			{cK1, "mock-get-1a"},
			{cK2, "mock-get-2b"},
			{cK1, "mock-get-1b"},
		} {
			if ok, m, diag := matchVarWithFlakyHeaders(t, newHTTP(), vdb, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+want.key, "", nil)); !ok || m.Name != want.mock {
				t.Fatalf("round C GET %s failed: ok=%v mock=%v want=%s diag=%+v", want.key, ok, m, want.mock, diag)
			}
		}
	})

	t.Run("tied_gets_ambiguous_colliding_sources_fail_closed", func(t *testing.T) {
		const (
			recK0, liveK0 = "00000000-0000-4000-8000-000000000000", "aaaaaaaa-0000-4000-8000-000000000000"
			recK1, recK2  = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
			sameLive      = "99999999-9999-4999-8999-999999999999"
		)
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		// Three distinct earlier sources: source-0 holds liveK0 (causing res.Index
		// mock-get-0 to fail learnPlan), while source-1 and source-2 both produced
		// sameLive in the live run -> tied mock-get-1 and mock-get-2 both hold a
		// bound variable with DIFFERENT signatures and MUST fail closed.
		tr.Served(test, learn.Earlier{
			Mock: "mock-put-0", At: learnAt, Own: true,
			Seen: []learn.Seen{{Side: learn.Request, Leaf: learn.Leaf{Path: "body.data._id", Type: learn.String, Value: recK0}, Live: liveK0, Place: "body.data._id"}},
		})
		tr.Served(test, learn.Earlier{
			Mock: "mock-put-1", At: learnAt.Add(time.Second), Own: true,
			Seen: []learn.Seen{{Side: learn.Request, Leaf: learn.Leaf{Path: "body.data._id", Type: learn.String, Value: recK1}, Live: sameLive, Place: "body.data._id"}},
		})
		tr.Served(test, learn.Earlier{
			Mock: "mock-put-2", At: learnAt.Add(2 * time.Second), Own: true,
			Seen: []learn.Seen{{Side: learn.Request, Leaf: learn.Leaf{Path: "body.data._id", Type: learn.String, Value: recK2}, Live: sameLive, Place: "body.data._id"}},
		})
		db := &learnDb{perTest: []*models.Mock{
			learnRecorded("mock-get-0", 3*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK0, "", nil, `{"data":{"v":0}}`),
			learnRecorded("mock-get-1", 4*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK1, "", nil, `{"data":{"v":1}}`),
			learnRecorded("mock-get-2", 5*time.Second, "GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+recK2, "", nil, `{"data":{"v":2}}`),
		}}
		ctx := learn.WithTracker(context.Background(), tr)

		served, miss, err := h.learnMatch(ctx, live("GET", "/v1/secret/data/keploy/personal-access-tokens/keploy.io/"+sameLive, "", nil), db, n, opts)
		if err != nil || served != nil || miss == nil {
			t.Fatalf("ambiguous tied sources unexpectedly matched: served=%v miss=%+v err=%v; want fail-closed miss", served, miss, err)
		}
	})

	t.Run("tied_gets_noise_or_echo_only_never_adopted", func(t *testing.T) {
		const (
			recK0       = "550e8400-e29b-41d4-a716-446655440000"
			liveK0      = "9f8e7d6c-5b4a-4321-8765-abcdef012345"
			recNoise    = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			liveUnbound = "b3a91c4e-8f20-4d6b-a51e-3c7d2f9e8104"
		)
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		// Serve a real earlier PUT through learnMatch so tracker holds its full
		// Payload (binding recK0 -> liveK0). Then mock-post-0 (res.Index) fails
		// learnPlan because recK0 != liveUnbound, while mock-post-noise (res.Tied)
		// succeeds learnPlan as pure KindNoise (tPlanWhy == "", zero bound var
		// uses); hasBoundVarUse must refuse it.
		db := &learnDb{perTest: []*models.Mock{
			learnRecorded("mock-put-0", 1*time.Second, "PUT", "/v1/seed", `{"id":"`+recK0+`"}`, nil, `{"ok":true}`),
			learnRecorded("mock-post-0", 2*time.Second, "POST", "/v1/items", `{"id":"`+recK0+`"}`, nil, `{"ok":true}`),
			learnRecorded("mock-post-noise", 3*time.Second, "POST", "/v1/items", `{"id":"`+recNoise+`"}`, nil, `{"ok":true}`),
		}}
		if served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/seed", `{"id":"`+liveK0+`"}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("seed PUT failed: served=%v miss=%+v err=%v", served, miss, err)
		}

		served, miss, err := h.learnMatch(ctx, live("POST", "/v1/items", `{"id":"`+liveUnbound+`"}`, nil), db, n, opts)
		if err != nil || served != nil || miss == nil {
			t.Fatalf("noise/echo-only tied candidate unexpectedly adopted: served=%v miss=%+v err=%v; want fail-closed miss", served, miss, err)
		}
	})

	t.Run("tied_discarded_echo_candidate_does_not_shift_tracker_names", func(t *testing.T) {
		const (
			recK0       = "550e8400-e29b-41d4-a716-446655440000"
			liveK0      = "9f8e7d6c-5b4a-4321-8765-abcdef012345"
			recEcho     = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			liveUnbound = "b3a91c4e-8f20-4d6b-a51e-3c7d2f9e8104"
		)
		h, n, opts := learnOn(t)
		tr := learn.NewTracker()
		tr.Begin()
		test := tr.Epoch()
		ctx := learn.WithTracker(context.Background(), tr)
		// Seed put uses body.ref (leaving "id" unclaimed in tracker).
		// On POST /v1/items with fresh liveUnbound:
		//   1. mock-post-0 (res.Index) carries recK0 -> fails learnPlan.
		//   2. mock-post-echo (res.Tied[0]) echoes body.id -> succeeds learnPlan
		//      as KindEcho (which would call tracker.Name for "body.id" if not
		//      probed read-only), then is rejected by !hasBoundVarUse.
		// Evaluating and discarding mock-post-echo must not claim "id" in tracker.
		db := &learnDb{perTest: []*models.Mock{
			learnRecorded("mock-put-0", 1*time.Second, "PUT", "/v1/seed0", `{"ref":"`+recK0+`"}`, nil, `{"ok":true}`),
			learnRecorded("mock-post-0", 2*time.Second, "POST", "/v1/items", `{"id":"`+recK0+`"}`, nil, `{"ok":true}`),
			learnRecorded("mock-post-echo", 3*time.Second, "POST", "/v1/items", `{"id":"`+recEcho+`"}`, nil, `{"id":"`+recEcho+`"}`),
		}}
		if served, miss, err := h.learnMatch(ctx, live("PUT", "/v1/seed0", `{"ref":"`+liveK0+`"}`, nil), db, n, opts); err != nil || miss != nil || served == nil {
			t.Fatalf("seed PUT 0 failed: served=%v miss=%+v err=%v", served, miss, err)
		}
		if served, miss, err := h.learnMatch(ctx, live("POST", "/v1/items", `{"id":"`+liveUnbound+`"}`, nil), db, n, opts); err != nil || served != nil || miss == nil {
			t.Fatalf("echo-only tied candidate unexpectedly adopted: served=%v miss=%+v err=%v; want fail-closed miss", served, miss, err)
		}
		gotName, ok := tr.Name(test, "mock-later", "body.id", nil)
		if !ok || gotName != "id" {
			t.Fatalf("tracker.Name after discarded echo tie = (%q, %v); want (\"id\", true) without -2 shift", gotName, ok)
		}
		tr.End()
	})
}
