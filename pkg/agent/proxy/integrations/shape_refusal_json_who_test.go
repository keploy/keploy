package integrations

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractJSONWHOPlaces_6(t *testing.T) {
	hasKey := func(res JSONWHOExtractResult, field, val string, who bool) bool {
		for _, k := range res.Keys {
			if k.Field == field && k.Value == val && k.Who == who {
				return true
			}
		}
		return false
	}
	hasMark := func(res JSONWHOExtractResult, mark string) bool {
		for _, m := range res.MarkedFields {
			if m == mark {
				return true
			}
		}
		return false
	}

	// prior revision S4: 2D and 3D JSON arrays preserve [][] / [][][] without collapsing.
	t.Run("2d_and_3d_arrays_keep_exact_rank_parity", func(t *testing.T) {
		body := []byte(`{"req_id":"3f8a2c91-7b4d-4e1a-9c6f-0a5b8d3e2f14","matrix":[["masked-alice@example.invalid"],["masked-bob@example.invalid"]],"cube":[[["cust-99"]]]}`)
		opts := JSONWHOExtractOptions{
			PathPrefix:   "body.1",
			PIIFieldsRaw: "email: body.1.matrix[][]",
		}
		res := ExtractJSONWHOPlaces(body, opts)
		if !res.Complete {
			t.Fatalf("expected Complete=true, got %+v", res)
		}
		if !hasKey(res, "body.1.matrix[][]", "masked-alice@example.invalid", true) {
			t.Fatalf("missing 2D matrix[][] alice key: %+v", res.Keys)
		}
		if !hasKey(res, "body.1.matrix[][]", "masked-bob@example.invalid", true) {
			t.Fatalf("missing 2D matrix[][] bob key: %+v", res.Keys)
		}
		if hasKey(res, "body.1.matrix[]", "masked-alice@example.invalid", true) {
			t.Fatalf("2D array must NOT collapse to 1D matrix[]: %+v", res.Keys)
		}
		if !hasKey(res, "body.1.cube[][][]", "cust-99", true) {
			t.Fatalf("missing 3D cube[][][] WHO prefix value: %+v", res.Keys)
		}
	})

	// prior revision S6: arrays of objects, filter {field,value} objects (both key orders),
	// json.Number WHO values, root JSON arrays, and non-JSON fail-closed.
	t.Run("arrays_filter_pairs_json_number_root_array_and_non_json", func(t *testing.T) {
		body := []byte(`{
			"recipients":[{"email":"alice@shop.test"},{"email":"bob@shop.test"}],
			"filters":[
				{"field":"customer_id","value":"cust-101"},
				{"value":"cust-202","field":"customer_id"}
			],
			"phone":9876543210,
			"request_id":"req-1"
		}`)
		res := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: recipients[].email, phone: phone",
		})
		if !res.Complete {
			t.Fatalf("expected Complete=true, got %+v", res)
		}
		for _, want := range []struct{ f, v string }{
			{"body.recipients[].email", "alice@shop.test"},
			{"body.recipients[].email", "bob@shop.test"},
			{"body.filters[].customer_id", "cust-101"},
			{"body.filters[].customer_id", "cust-202"},
			{"body.phone", "9876543210"},
		} {
			if !hasKey(res, want.f, want.v, true) {
				t.Fatalf("missing key (%s=%s): got %+v", want.f, want.v, res.Keys)
			}
		}

		// Root JSON array.
		rootArr := ExtractJSONWHOPlaces([]byte(`[{"email":"root-arr@shop.test"}]`), JSONWHOExtractOptions{PathPrefix: "body"})
		if !rootArr.Complete || !hasKey(rootArr, "body[].email", "root-arr@shop.test", true) {
			t.Fatalf("root array failed: %+v", rootArr)
		}

		// Non-JSON, empty, malformed, trailing garbage, non-UTF8 => Complete=false (UNKNOWN).
		for _, bad := range [][]byte{
			nil,
			[]byte("   "),
			[]byte("plain-text-payload"),
			[]byte("<xml><email>a@b.com</email></xml>"),
			[]byte(`{"email":"a@b.com"`),
			[]byte(`{"email":"a@b.com"} trailing`),
			{0xff, 0xfe, '{', '}'},
		} {
			r := ExtractJSONWHOPlaces(bad, JSONWHOExtractOptions{PathPrefix: "body"})
			if r.Complete || len(r.Keys) != 0 {
				t.Fatalf("unreadable input %q must return Complete=false, got %+v", string(bad), r)
			}
		}
	})

	// prior revision S3: deep nesting (>6, e.g. depth 16) and large neighbours NEVER
	// poison sibling WHO places; per-place limits mark ONLY that place.
	t.Run("deep_nesting_and_large_neighbour_never_poison_who", func(t *testing.T) {
		var bigArr strings.Builder
		bigArr.WriteString("[")
		for i := 0; i < 600; i++ {
			if i > 0 {
				bigArr.WriteString(",")
			}
			fmt.Fprintf(&bigArr, "%d", i)
		}
		bigArr.WriteString("]")
		bigBlob := strings.Repeat("a", 65536) // 64 KiB > 4096 MaxPlaceBytes (plain non-redacted)
		deep := `{"l1":{"l2":{"l3":{"l4":{"l5":{"l6":{"l7":{"l8":{"l9":{"l10":{"email":"deep@shop.test"}}}}}}}}}}}`
		body := fmt.Sprintf(`{"numbers":%s,"blob":%q,"nested":%s,"customer_id":"cust-alive"}`, bigArr.String(), bigBlob, deep)

		res := ExtractJSONWHOPlaces([]byte(body), JSONWHOExtractOptions{PathPrefix: "body"})
		if !res.Complete {
			t.Fatalf("deep nesting + large non-WHO neighbour must remain Complete=true, got %+v", res)
		}
		if !hasKey(res, "body.nested.l1.l2.l3.l4.l5.l6.l7.l8.l9.l10.email", "deep@shop.test", true) {
			t.Fatalf("deep email missing: %+v", res.Keys)
		}
		if !hasKey(res, "body.customer_id", "cust-alive", true) {
			t.Fatalf("neighbour customer_id poisoned by large blob/array: %+v", res.Keys)
		}

		// Oversized WHO value fails closed via leftOut (Complete=false).
		overWho := fmt.Sprintf(`{"email":%q,"customer_id":"cust-intact"}`, strings.Repeat("a", 5000)+"@shop.test")
		resOver := ExtractJSONWHOPlaces([]byte(overWho), JSONWHOExtractOptions{PathPrefix: "body", MaxPlaceBytes: 256})
		if resOver.Complete {
			t.Fatalf("oversized WHO value must fail closed via leftOut (Complete=false), got %+v", resOver)
		}

		// Per-place value-count overflow marks ONLY that place, leaving sibling WHO intact.
		var manyEmails strings.Builder
		manyEmails.WriteString(`{"emails":[`)
		for i := 0; i < 80; i++ {
			if i > 0 {
				manyEmails.WriteString(",")
			}
			fmt.Fprintf(&manyEmails, `"u%d@shop.test"`, i)
		}
		manyEmails.WriteString(`],"customer_id":"cust-ok"}`)
		resMany := ExtractJSONWHOPlaces([]byte(manyEmails.String()), JSONWHOExtractOptions{PathPrefix: "body", MaxValuesPerPlace: 16})
		if !resMany.Complete {
			t.Fatalf("per-place value overflow must keep Complete=true, got %+v", resMany)
		}
		if !hasMark(resMany, "body.emails[]") {
			t.Fatalf("overflowed body.emails[] must be marked, got %+v", resMany.MarkedFields)
		}
		if !hasKey(resMany, "body.customer_id", "cust-ok", true) {
			t.Fatalf("sibling customer_id must remain extracted, got %+v", resMany.Keys)
		}
		for _, k := range resMany.Keys {
			if k.Field == "body.emails[]" {
				t.Fatalf("overflowed place keys must be dropped, found %+v", k)
			}
		}

		// Pathological depth > MaxDepth => Complete=false.
		tooDeep := strings.Repeat(`{"a":`, 10) + `"x"` + strings.Repeat(`}`, 10)
		resTooDeep := ExtractJSONWHOPlaces([]byte(tooDeep), JSONWHOExtractOptions{MaxDepth: 8})
		if resTooDeep.Complete {
			t.Fatalf("depth > MaxDepth must return Complete=false")
		}
	})

	// prior revision S5: NUL-joined JSON fragments parse cleanly; mixed NUL+non-JSON fails closed.
	t.Run("nul_joined_json_fragments", func(t *testing.T) {
		good := []byte("{\"email\":\"alice@example.com\"}\x00{\"note\":\"ok\",\"customer_id\":\"cust-7\"}")
		res := ExtractJSONWHOPlaces(good, JSONWHOExtractOptions{PathPrefix: "body"})
		if !res.Complete || !hasKey(res, "body.email", "alice@example.com", true) || !hasKey(res, "body.customer_id", "cust-7", true) {
			t.Fatalf("valid NUL-joined JSON failed: %+v", res)
		}
		bad := []byte("{\"email\":\"alice@example.com\"}\x00not-json")
		if r := ExtractJSONWHOPlaces(bad, JSONWHOExtractOptions{PathPrefix: "body"}); r.Complete {
			t.Fatalf("NUL-joined invalid tail must return Complete=false, got %+v", r)
		}
	})

	// prior revision S1/S2 & prior revision S4: known WHO fields without keployPII,
	// redacted placeholders -> MarkedFields, non-WHO Mock.Noise sibling -> MarkedFields,
	// truncated keployPIIFields & blanked whole-request -> Complete=false.
	t.Run("known_who_redacted_marked_noise_and_truncated_pii", func(t *testing.T) {
		// S2: known WHO field without PlaceMatcher or PIIFieldsRaw.
		rNoMeta := ExtractJSONWHOPlaces([]byte(`{"customer_id":"3f8a2c91-7b4d-4e1a-9c6f-0a5b8d3e2f14","note":"ok"}`), JSONWHOExtractOptions{PathPrefix: "body"})
		if !rNoMeta.Complete || !hasKey(rNoMeta, "body.customer_id", "3f8a2c91-7b4d-4e1a-9c6f-0a5b8d3e2f14", true) {
			t.Fatalf("known WHO UUID without metadata must extract Who=true: %+v", rNoMeta)
		}

		// S4 #2: redacted WHO placeholder goes to MarkedFields (never false-refused).
		for _, ph := range []string{"[REDACTED]", "KEPLOY_REDACTED", "***", "<masked>"} {
			rRed := ExtractJSONWHOPlaces([]byte(fmt.Sprintf(`{"email":%q,"tier":"gold"}`, ph)), JSONWHOExtractOptions{PathPrefix: "body"})
			if !rRed.Complete || !hasMark(rRed, "body.email") || hasKey(rRed, "body.email", ph, true) {
				t.Fatalf("placeholder %q must mark body.email without indexing: %+v", ph, rRed)
			}
		}

		// S4 #3: non-WHO Mock.Noise sibling marked when IncludePlainNonWHO=true.
		mNoise := &models.Mock{
			Name:  "m-noise",
			Kind:  models.HTTP,
			Noise: []string{"^fake@shop\\.test$", "^fake-alice$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": "email: email",
					"keployPIINoise":  "1",
				},
			},
		}
		rpm := mocknoise.NewRequestPlaceMatcher(mNoise)
		rNoise := ExtractJSONWHOPlaces([]byte(`{"email":"fake@shop.test","nickname":"fake-alice","tier":"gold"}`), JSONWHOExtractOptions{
			PathPrefix:         "body",
			PlaceMatcher:       rpm,
			PIIFieldsRaw:       mNoise.Spec.Metadata["keployPIIFields"],
			IncludePlainNonWHO: true,
		})
		if !rNoise.Complete {
			t.Fatalf("expected Complete=true, got %+v", rNoise)
		}
		if !hasKey(rNoise, "body.email", "fake@shop.test", true) {
			t.Fatalf("expected WHO email extracted, got %+v", rNoise.Keys)
		}
		if !hasMark(rNoise, "body.nickname") || hasKey(rNoise, "body.nickname", "fake-alice", false) {
			t.Fatalf("Mock.Noise-matched non-WHO nickname must be marked, got %+v", rNoise)
		}
		if !hasKey(rNoise, "body.tier", "gold", false) {
			t.Fatalf("clear non-WHO tier should still be extracted, got %+v", rNoise.Keys)
		}

		// Explicit user MarkedFields (e.g. ReqBodyNoise) marks field and skips key.
		rUserMark := ExtractJSONWHOPlaces([]byte(`{"email":"alice@shop.test","customer_id":"cust-1"}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			MarkedFields: map[string]struct{}{"body.email": {}},
		})
		if !rUserMark.Complete || !hasMark(rUserMark, "body.email") || hasKey(rUserMark, "body.email", "alice@shop.test", true) || !hasKey(rUserMark, "body.customer_id", "cust-1", true) {
			t.Fatalf("user MarkedFields mismatch: %+v", rUserMark)
		}

		// Truncated / malformed keployPIIFields => Complete=false.
		for _, badPII := range []string{
			"email: email, and more",
			"email: email, ...",
			"email: email, \u2026",
			"email: a field",
			": email",
		} {
			rTrunc := ExtractJSONWHOPlaces([]byte(`{"email":"alice@shop.test"}`), JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: badPII})
			if rTrunc.Complete {
				t.Fatalf("PIIFieldsRaw=%q must fail closed (Complete=false), got %+v", badPII, rTrunc)
			}
		}

		// Whole-request blanked PlaceMatcher => Complete=false.
		mBlank := &models.Mock{
			Name: "m-blank",
			Kind: models.HTTP,
			Spec: models.MockSpec{Metadata: map[string]string{"keployPII": "blanked"}},
		}
		if rBlank := ExtractJSONWHOPlaces([]byte(`{"email":"alice@shop.test"}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PlaceMatcher: mocknoise.NewRequestPlaceMatcher(mBlank),
		}); rBlank.Complete {
			t.Fatalf("blanked PlaceMatcher must return Complete=false")
		}
	})
}

func TestExtractJSONWHOPlaces_EndToEndWithShapeRefusalIndex_200Callers(t *testing.T) {
	// Proves the shared extractor + ShapeRefusalIndex together:
	// Asymmetric keployPIIFields across recordings (prior revision S4 #1)
	// - 2D array + json.Number + deep nesting + huge non-WHO neighbour
	// - 200 concurrent never-recorded callers refuse with 0 warm loads
	// - Recorded customer does NOT falsely refuse.
	recs := []*models.Mock{
		{
			Name: "rec-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Body: `{"email":"alice@shop.test","phone":5550101,"matrix":[["alice-m"]],"big":` + fmt.Sprintf("%q", strings.Repeat("z", 8192)) + `,"request_id":"u-1"}`},
				Metadata: map[string]string{"keployPIIFields": "email: body.email"},
			},
		},
		{
			Name: "rec-2",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Body: `{"email":"bob@shop.test","phone":5550102,"matrix":[["bob-m"]],"request_id":"u-2"}`},
				Metadata: map[string]string{"keployPIIFields": "email: body.email, phone: body.phone, email: body.matrix[][]"},
			},
		},
	}

	db := newShapeRefusalStructuralTestDB()
	var streamCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/shared-json-who-e2e",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			for _, m := range recs {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			ex := ExtractJSONWHOPlaces([]byte(m.Spec.HTTPReq.Body), JSONWHOExtractOptions{
				PathPrefix:   "body",
				PIIFieldsRaw: m.Spec.Metadata["keployPIIFields"],
			})
			if !ex.Complete {
				return ShapeRefusalRecordingFacts{Name: m.Name, Undecided: true, MarkedFields: ex.MarkedFields}
			}
			return ShapeRefusalRecordingFacts{
				Name:         m.Name,
				BareReceipt:  true,
				Keys:         ex.Keys,
				MarkedFields: ex.MarkedFields,
			}
		},
	}

	// Warm build + confirm rec-1's phone despite asymmetric keployPIIFields on rec-1.
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("build failed: %+v", res)
	}
	liveRec1 := ExtractJSONWHOPlaces([]byte(`{"email":"alice@shop.test","phone":5550101,"request_id":"fresh-999"}`), JSONWHOExtractOptions{PathPrefix: "body"})
	if !liveRec1.Complete {
		t.Fatalf("live rec1 extract failed")
	}
	if q := res.Index.Query(liveRec1.Keys, true, nil); q.Outcome == ShapeRefusalDefinitelyNone {
		t.Fatalf("recorded rec-1 with asymmetric keployPIIFields must NOT be falsely refused: %+v", q)
	}
	db.consumeOne("rec-1")

	// 200 concurrent never-recorded callers: 0 rebuilds, 200/200 refused!
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			live := ExtractJSONWHOPlaces([]byte(fmt.Sprintf(`{"email":"ghost-%03d@evil.test","request_id":"fresh-%d"}`, i, i)), JSONWHOExtractOptions{PathPrefix: "body"})
			if !live.Complete {
				t.Errorf("caller %d extract incomplete", i)
				return
			}
			r := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
			if q := r.Index.Query(live.Keys, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
				t.Errorf("caller %d never-recorded WHO must refuse, got %+v", i, q)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := streamCalls.Load(); got != 1 {
		t.Fatalf("expected 1 stream pass across confirm+consume+200 callers, got %d", got)
	}
}

func TestExtractJSONWHOPlaces_All9RealProtocolPIIFields_RecordedConfirmedAndStrangerRefused(t *testing.T) {
	// Tests every real keployPIIFields format across all 9 protocols (6 whole-body
	// labels + 3 exact-field paths): for each one, a recorded customer with a
	// brand-new request_id MUST NOT be refused, while a never-recorded customer
	// MUST be refused at once (ShapeRefusalDefinitelyNone) even on bare receipts.
	cases := []struct {
		proto     string
		piiFields string
	}{
		{"memcached", "email: memcached"},
		{"couchbase", "email: couchbase"},
		{"zookeeper", "email: zookeeper"},
		{"generic", "email: generic"},
		{"sqs", "email: request.body.MessageBody"},
		{"aerospike", "email: aerospike.meta.raw_body"},
		{"kafka", "email: topics[0].partitions[0].recordbatches[0].records[].value.email"},
		{"pulsar", "email: pulsar.payloadData.email"},
		{"sqlserver", "email: generic.p1.email"},
	}

	for _, tc := range cases {
		t.Run(tc.proto, func(t *testing.T) {
			rec := &models.Mock{
				Name: tc.proto + "-rec-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Body: `{"email":"enc-cust-00001@shop.test","request_id":"11111111-1111-4111-8111-111111111111","line_id":"line-01"}`,
					},
					Metadata: map[string]string{
						"keployPII":       "v1:test",
						"keployPIIFields": tc.piiFields,
						"keployPIINoise":  "1",
					},
				},
			}
			db := newShapeRefusalStructuralTestDB()
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: "PROTO:" + tc.proto,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					visit(rec)
					return nil
				},
				Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
					ex := ExtractJSONWHOPlaces([]byte(m.Spec.HTTPReq.Body), JSONWHOExtractOptions{
						PathPrefix:   "body",
						PlaceMatcher: mocknoise.NewRequestPlaceMatcher(m),
						PIIFieldsRaw: m.Spec.Metadata["keployPIIFields"],
					})
					if !ex.Complete {
						return ShapeRefusalRecordingFacts{Name: m.Name, Undecided: true, MarkedFields: ex.MarkedFields}
					}
					return ShapeRefusalRecordingFacts{
						Name:         m.Name,
						BareReceipt:  true,
						Keys:         ex.Keys,
						MarkedFields: ex.MarkedFields,
					}
				},
			})
			if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
				t.Fatalf("%s build failed: %+v", tc.proto, res)
			}

			// Recorded customer with a brand-new request_id MUST NOT be refused.
			liveRec := ExtractJSONWHOPlaces(
				[]byte(`{"email":"enc-cust-00001@shop.test","request_id":"99999999-9999-4999-8999-999999999999","line_id":"line-01"}`),
				JSONWHOExtractOptions{PathPrefix: "body"},
			)
			if !liveRec.Complete {
				t.Fatalf("%s live recorded extract incomplete", tc.proto)
			}
			if q := res.Index.Query(liveRec.Keys, true, nil); q.Outcome == ShapeRefusalDefinitelyNone {
				t.Fatalf("%s recorded customer with new request_id falsely refused: %+v", tc.proto, q)
			}

			// Never-recorded stranger MUST be refused at once even on bare receipt.
			liveStranger := ExtractJSONWHOPlaces(
				[]byte(`{"email":"stranger@evil.test","request_id":"88888888-8888-4888-8888-888888888888","line_id":"line-01"}`),
				JSONWHOExtractOptions{PathPrefix: "body"},
			)
			if !liveStranger.Complete {
				t.Fatalf("%s live stranger extract incomplete", tc.proto)
			}
			if q := res.Index.Query(liveStranger.Keys, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
				t.Fatalf("%s never-recorded stranger must refuse (DefinitelyNone), got %+v", tc.proto, q)
			}
		})
	}
}

func TestMatchNoiseFieldPath_17RealProtocolMarksAndBareEnvelopeLeaves(t *testing.T) {
	// 17 real protocol recorded mark forms (L-A) + bare envelope-named leaves (L-B)
	// plus negative guards ensuring nested body.body.* and cross-envelope marks
	// never over-match unrelated fields.
	rows := []struct {
		name  string
		mark  string
		field string
		want  bool
	}{
		// 17 real protocol marks (one per protocol).
		{"01_http_body_email", "http.body.email", "body.email", true},
		{"02_http2_body_email", "http2.body.email", "body.email", true},
		{"03_grpc_email", "grpc.email", "body.1.email", true},
		{"04_generic_email", "generic.email", "body.email", true},
		{"05_mysql_email", "mysql.email", "email", true},
		{"06_mongo_email", "mongo.email", "body.email", true},
		{"07_postgres_email", "postgres.email", "email", true},
		{"08_postgresv2_email", "postgresv2.email", "email", true},
		{"09_postgresv3_email", "postgresv3.email", "email", true},
		{"10_redis_email", "redis.email", "body.email", true},
		{"11_kafka_records_value_email", "email", "topics[0].partitions[0].recordbatches[0].records[0].value.email", true},
		{"12_pulsar_payloaddata_email", "pulsar.payloadData.email", "body.email", true},
		{"13_sqs_messagebody_email", "sqs.messagebody.email", "body.email", true},
		{"14_memcached_mail", "memcached.mail", "mail", true},
		{"15_couchbase_email", "couchbase.email", "body.email", true},
		{"16_aerospike_raw_body_email", "aerospike.meta.raw_body.email", "body.email", true},
		{"17_zookeeper_contact", "zookeeper.contact", "contact", true},
		// Short Kafka record path + hbase/dns bonus checks.
		{"kafka_short_records_value_email", "email", "records[0].value.email", true},
		{"hbase_email", "hbase.email", "email", true},
		{"dns_email", "dns.email", "email", true},
		// L-B: bare envelope-named marks match same-named leaf inside body without
		// disabling unrelated fields in body.
		{"lb_bare_query_matches_body_query", "query", "body.query", true},
		{"lb_bare_header_matches_body_header", "header", "body.header", true},
		{"lb_bare_path_matches_body_path", "path", "body.path", true},
		{"lb_bare_query_does_not_match_body_email", "query", "body.email", false},
		{"lb_bare_header_does_not_match_body_email", "header", "body.email", false},
		{"lb_explicit_url_query_does_not_match_body_query", "url.query", "body.query", false},
		// S-D regression guard: nested body.body.* must NEVER become "*".
		{"sd_nested_body_wildcard_still_scoped", "body.body.*", "body.email", false},
		{"sd_nested_body_wildcard_covers_child", "body.body.*", "body.body.trace", true},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := mocknoise.MatchNoiseFieldPath(tc.mark, tc.field); got != tc.want {
				t.Fatalf("MatchNoiseFieldPath(%q, %q) = %v, want %v", tc.mark, tc.field, got, tc.want)
			}
		})
	}

	// End-to-end ShapeRefusalIndex.Query with raw protocol-prefixed mark (L-A)
	// and bare GraphQL "query" mark (L-B): both fail closed to Undecided (no false refusal).
	t.Run("end_to_end_query_with_raw_protocol_mark_and_graphql_query_mark", func(t *testing.T) {
		db := newShapeRefusalStructuralTestDB()
		mocks := []*models.Mock{{Name: "r0", Kind: models.HTTP}}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/la-lb-e2e",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(mocks[0])
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:         m.Name,
					MarkedFields: []string{"http.body.email", "query"},
					Keys: []ShapeRefusalKey{
						{Field: "body.email", Value: "alice@shop.test", Who: true},
						{Field: "body.query", Value: "{ users { id } }", Who: true},
					},
				}
			},
		})
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "bob@shop.test", Who: true}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("http.body.email mark must make Query return Undecided, got %+v", q)
		}
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.query", Value: "{ orders { id } }", Who: true}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("bare query mark must cover body.query and return Undecided, got %+v", q)
		}
	})

	// Unknown future MockKind ("ClickHouse") + L3 ("and 3 more") + L4 ("XXX"/"###").
	t.Run("dynamic_mock_kind_and_l3_l4_guards", func(t *testing.T) {
		rCH := ExtractJSONWHOPlaces([]byte(`{"pan":"PAN-CH"}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			MockKind:     models.Kind("ClickHouse"),
			PIIFieldsRaw: "pan: clickhouse",
		})
		if !rCH.Complete || len(rCH.Keys) != 1 || rCH.Keys[0].Field != "body.pan" || rCH.Keys[0].Value != "PAN-CH" || !rCH.Keys[0].Who {
			t.Fatalf("dynamic MockKind ClickHouse failed: %+v", rCH)
		}
		if r := ExtractJSONWHOPlaces([]byte(`{"email":"a@b.com"}`), JSONWHOExtractOptions{PIIFieldsRaw: "email: body.email, and 3 more"}); r.Complete {
			t.Fatalf("and 3 more truncation must return Complete=false")
		}
		for _, ph := range []string{"XXX", "####"} {
			r := ExtractJSONWHOPlaces([]byte(fmt.Sprintf(`{"email":%q}`, ph)), JSONWHOExtractOptions{PathPrefix: "body"})
			if !r.Complete || len(r.MarkedFields) != 1 || r.MarkedFields[0] != "body.email" {
				t.Fatalf("placeholder %q must mark body.email: %+v", ph, r)
			}
		}
	})

	// shared mocknoise.MaybeSamePlace used by extractor, index, and LearnServe.
	t.Run("shared_maybe_same_place_for_learnserve_and_extractor", func(t *testing.T) {
		for _, tc := range []struct {
			mark, place string
			want        bool
		}{
			{"items[].note[]", "items[3].note[0]", true},
			{"items[0].v", "items[].v", true},
			{"items[0].v", "items[1].v", false},
			{"1[].2[]", "1[0].2[3]", true},
			{"1[].2[]", "3[].4[]", false},
			{"header.x-req", "body.x-req", false},
			{"body.1.email", "body.2.email", false},
			{"items[0].v", "body.wrapper.items[].v", true},
			{"grpc.body.1[0].2[0]", "body.1[].2[]", true},
			{"body.headers.1.value", "body.headers[].value", true},
		} {
			if got := mocknoise.MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		}
	})

	// T1 + explicit MessageBody mark guard.
	t.Run("mongo_root_array_pii_and_marked_messagebody_envelope", func(t *testing.T) {
		rMongo := ExtractJSONWHOPlaces([]byte(`[{"mail":"m@shop.test"}]`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PIIFieldsRaw: "email: mongo.[].mail",
		})
		if !rMongo.Complete || len(rMongo.Keys) != 1 || rMongo.Keys[0].Field != "body[].mail" || rMongo.Keys[0].Value != "m@shop.test" {
			t.Fatalf("mongo.[].mail extraction failed: %+v", rMongo)
		}
		rMarkedMB := ExtractJSONWHOPlaces(
			[]byte(`{"MessageBody":"{\"email\":\"alice@shop.test\"}"}`),
			JSONWHOExtractOptions{
				PathPrefix:   "body",
				MarkedFields: map[string]struct{}{"body.messagebody": {}},
			},
		)
		if !rMarkedMB.Complete || len(rMarkedMB.Keys) != 0 || len(rMarkedMB.MarkedFields) != 1 || (rMarkedMB.MarkedFields[0] != "body.messagebody" && rMarkedMB.MarkedFields[0] != "body.messagebody.email") {
			t.Fatalf("explicitly marked body.messagebody must not emit inner WHO keys: %+v", rMarkedMB)
		}
	})

	// Random UUIDs and hex IDs containing "acc" must NEVER trigger IsWHOValuePrefix
	// (prevents false refusal of ~1/400 recorded callers on request_id/line_id).
	t.Run("uuid_and_hex_acc_never_trigger_who_value_prefix", func(t *testing.T) {
		for _, nonWHO := range []string{
			"2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
			"9acc0aa7-0351-47b8-a812-b80ceb3a79c9",
			"acc01234-5678-4abc-9def-0123456789ab",
			"2ef5acc8-suffix",
			"acc12345",
			"acc01234deadbeef",
		} {
			if mocknoise.IsWHOValuePrefix(nonWHO) {
				t.Fatalf("IsWHOValuePrefix(%q) = true, want false", nonWHO)
			}
			r := ExtractJSONWHOPlaces([]byte(fmt.Sprintf(`{"request_id":%q,"email":"alice@shop.test"}`, nonWHO)), JSONWHOExtractOptions{PathPrefix: "body"})
			if !r.Complete || len(r.Keys) != 1 || r.Keys[0].Field != "body.email" {
				t.Fatalf("UUID/hex request_id %q must not emit as WHO: %+v", nonWHO, r)
			}
		}
		for _, realWHO := range []string{
			"cust-24567",
			"acc-24567",
			"acc_12345",
			"acct:99",
			"tenant-2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
			"cust24567",
			"user4711",
		} {
			if !mocknoise.IsWHOValuePrefix(realWHO) {
				t.Fatalf("IsWHOValuePrefix(%q) = false, want true", realWHO)
			}
		}
	})
}

func TestExtractJSONWHOPlaces_R6OversizedAndMaskedParity(t *testing.T) {
	// Small MaxPlaceBytes forces valOver on short placeholders like "[REDACTED]".
	resSmallCap := ExtractJSONWHOPlaces(
		[]byte(`{"note":"[REDACTED]","customer_id":"c1"}`),
		JSONWHOExtractOptions{PathPrefix: "body", MaxPlaceBytes: 4},
	)
	if resSmallCap.Complete {
		t.Fatalf("MaxPlaceBytes=4 with [REDACTED] must fail closed, got %+v", resSmallCap)
	}

	// Oversized placeholders inside filter-pair value and array elements fail closed.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"filter_oversized_stars", fmt.Sprintf(`{"filters":[{"field":"note","value":%q}]}`, strings.Repeat("*", 4097))},
		{"array_oversized_hash", fmt.Sprintf(`{"tags":["ok",%q]}`, strings.Repeat("#", 4097))},
		{"stars_redacted_stars", `{"note":"***REDACTED***","customer_id":"cust-1"}`},
		{"bearer_redacted_dash", `{"note":"Bearer REDACTED-123","customer_id":"cust-1"}`},
		{"bracket_redacted_tag", `{"note":"[REDACTED:pii]","customer_id":"cust-1"}`},
	} {
		res := ExtractJSONWHOPlaces([]byte(tc.body), JSONWHOExtractOptions{PathPrefix: "body"})
		if res.Complete {
			t.Fatalf("%s: expected Complete=false, got %+v", tc.name, res)
		}
	}
}
