package integrations

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestExtractJSONWHOPlaces(t *testing.T) {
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

	// Mirror S1: WHO-named parent object or WHO PathPrefix MUST NOT mark
	// non-WHO descendants (request_id, last_seen_at) as Who: true.
	t.Run("MirrorS1_who_parent_and_prefix_never_mark_request_id_or_timestamp_as_who", func(t *testing.T) {
		body := []byte(`{"user":{"id":"u-1","email":"alice@shop.test","request_id":"11111111-1111-4111-8111-111111111111","last_seen_at":"2026-12-30T10:00:00Z"}}`)
		res := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{PathPrefix: "body"})
		if !res.Complete {
			t.Fatalf("S1: expected Complete=true, got %+v", res)
		}
		if !hasKey(res, "body.user.id", "u-1", true) || !hasKey(res, "body.user.email", "alice@shop.test", true) {
			t.Fatalf("S1: direct WHO child leaves missing: %+v", res.Keys)
		}
		if hasKey(res, "body.user.request_id", "11111111-1111-4111-8111-111111111111", true) {
			t.Fatalf("S1: body.user.request_id must NOT be Who=true (causes false refusal on fresh UUID): %+v", res.Keys)
		}
		if hasKey(res, "body.user.last_seen_at", "2026-12-30T10:00:00Z", true) {
			t.Fatalf("S1: body.user.last_seen_at must NOT be Who=true (causes false refusal on clock drift): %+v", res.Keys)
		}

		// WHO-named PathPrefix ("body.customer") must not turn request_id into WHO.
		resPref := ExtractJSONWHOPlaces([]byte(`{"request_id":"req-1","status":"ok","email":"alice@shop.test"}`), JSONWHOExtractOptions{PathPrefix: "body.customer"})
		if !resPref.Complete || hasKey(resPref, "body.customer.request_id", "req-1", true) || hasKey(resPref, "body.customer.status", "ok", true) {
			t.Fatalf("S1: WHO PathPrefix poisoned non-WHO fields: %+v", resPref.Keys)
		}
	})

	// Mirror S2: adversarial 4 MiB inputs (deep long-key nesting + 500k tiny keys;
	// 4 MiB of NUL bytes; many NUL-separated "{}") fail closed quickly with bounded RAM.
	t.Run("MirrorS2_adversarial_4MiB_inputs_fail_closed_fast", func(t *testing.T) {
		start := time.Now()
		nuls := bytes.Repeat([]byte{0}, 4<<20)
		if r := ExtractJSONWHOPlaces(nuls, JSONWHOExtractOptions{PathPrefix: "body"}); r.Complete {
			t.Fatalf("S2: 4 MiB NULs must return Complete=false")
		}
		manyFrags := bytes.Repeat([]byte("{}\x00"), 1000)
		if r := ExtractJSONWHOPlaces(manyFrags, JSONWHOExtractOptions{PathPrefix: "body"}); r.Complete {
			t.Fatalf("S2: >64 NUL fragments must return Complete=false")
		}
		// Deep long keys exceeding path cap + thousands of sibling keys.
		var deep strings.Builder
		longKey := strings.Repeat("a", 500)
		for i := 0; i < 6; i++ {
			fmt.Fprintf(&deep, `{%q:`, longKey)
		}
		deep.WriteString(`{"k0":null,"k1":null}`)
		deep.WriteString(strings.Repeat("}", 6))
		if r := ExtractJSONWHOPlaces([]byte(deep.String()), JSONWHOExtractOptions{PathPrefix: "body"}); r.Complete {
			t.Fatalf("S2: oversized cumulative path must fail closed (Complete=false)")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("S2: adversarial inputs took too long (%v)", elapsed)
		}
	})

	// Dedup S2 + Mirror S3.1: >256 unique marks MUST fail closed on THIS recording
	// (Complete=false) and NEVER emit "*" to poison neighbours.
	t.Run("MirrorS3_1_DedupS2_over_256_marks_never_emits_wildcard", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("{")
		for i := 0; i < 270; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `"email_%03d":"[REDACTED]"`, i)
		}
		sb.WriteString("}")
		res := ExtractJSONWHOPlaces([]byte(sb.String()), JSONWHOExtractOptions{PathPrefix: "body"})
		if res.Complete || hasMark(res, "*") {
			t.Fatalf("S3.1: >256 unique marks must return Complete=false without '*': %+v", res)
		}

		db := newShapeRefusalStructuralTestDB()
		recs := []*models.Mock{
			{Name: "rec-many-marks", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Body: sb.String()}}},
			{Name: "rec-clean", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Body: `{"email":"alice@shop.test"}`}}},
		}
		built := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/s3-1-no-poison",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range recs {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				ex := ExtractJSONWHOPlaces([]byte(m.Spec.HTTPReq.Body), JSONWHOExtractOptions{PathPrefix: "body"})
				if !ex.Complete {
					return ShapeRefusalRecordingFacts{Name: m.Name, Undecided: true, MarkedFields: ex.MarkedFields}
				}
				return ShapeRefusalRecordingFacts{Name: m.Name, BareReceipt: true, Keys: ex.Keys, MarkedFields: ex.MarkedFields}
			},
		})
		if built.Index == nil || built.Index.hasWildcardMark {
			t.Fatalf("S3.1: ShapeRefusalIndex must NOT have hasWildcardMark=true")
		}
	})

	// Dedup S3 + Mirror S3.2-S3.5: literal '*' keys, empty "" key, oversized key,
	// PIIFieldsRaw wildcards, literal "emails[]" / dotted marked key collisions.
	t.Run("MirrorS3_2_to_5_DedupS3_metachar_empty_oversized_keys_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			opts JSONWHOExtractOptions
		}{
			{"literal_star_key", `{"user*":"[REDACTED]","username":"alice"}`, JSONWHOExtractOptions{PathPrefix: "body"}},
			{"bare_star_key", `{"*":"[REDACTED]","email":"alice@x"}`, JSONWHOExtractOptions{IncludePlainNonWHO: true}},
			{"empty_key_in_who_obj", `{"customer":{"":"[REDACTED]","id":"cust-1"}}`, JSONWHOExtractOptions{PathPrefix: "body"}},
			{"empty_root_key", `{"":"[REDACTED]","email":"alice@x"}`, JSONWHOExtractOptions{PathPrefix: "body", IncludePlainNonWHO: true}},
			{"oversized_key_hiding_who", fmt.Sprintf(`{%q:{"email":"hidden@shop.test"},"customer_id":"cust-1"}`, strings.Repeat("k", 300)), JSONWHOExtractOptions{PathPrefix: "body", MaxPlaceBytes: 128}},
			{"literal_brackets_key", `{"emails[]":"[REDACTED]","emails":["alice@shop.test"]}`, JSONWHOExtractOptions{PathPrefix: "body"}},
			{"dotted_key_marked_collision", `{"a.b":"[REDACTED]","a":{"b":"alice@shop.test"}}`, JSONWHOExtractOptions{PathPrefix: "body", IncludePlainNonWHO: true}},
			{"pii_wildcard_star", `{"email":"alice@shop.test","request_id":"r-1"}`, JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: *"}},
			{"pii_wildcard_body_star", `{"email":"alice@shop.test","request_id":"r-1"}`, JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: body.*"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if r := ExtractJSONWHOPlaces([]byte(tc.body), tc.opts); r.Complete {
					t.Fatalf("%s must fail closed (Complete=false), got Complete=true keys=%+v marks=%+v", tc.name, r.Keys, r.MarkedFields)
				}
			})
		}
	})

	// Mirror S4 + Dedup S1: non-Kafka .value./.key. not stripped, whole-body non-WHO
	// kinds + bare-kind leaves not dropped, request/response struct prefixes,
	// request.body.name not broadened to items[].name, concrete array marks respected,
	// and real 17-protocol table using non-IsWHOField leaf "mail"/"pan"/"card".
	t.Run("MirrorS4_DedupS1_pii_prefixes_concrete_array_indices_and_17_protocols_non_email_leaf", func(t *testing.T) {
		// S4.1: non-Kafka body.meta.value.name must NOT broaden to body.items[].name.
		resMetaVal := ExtractJSONWHOPlaces(
			[]byte(`{"meta":{"value":{"name":"Alice"}},"items":[{"name":"Widget"}]}`),
			JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: body.meta.value.name"},
		)
		if !resMetaVal.Complete || !hasKey(resMetaVal, "body.meta.value.name", "Alice", true) || hasKey(resMetaVal, "body.items[].name", "Widget", true) {
			t.Fatalf("S4.1: body.meta.value.name must not broaden to items[].name: %+v", resMetaVal.Keys)
		}

		// S4.3: request.body.name must NOT broaden to body.items[].name.
		resReqBodyName := ExtractJSONWHOPlaces(
			[]byte(`{"name":"Alice","items":[{"name":"Widget"}]}`),
			JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "name: request.body.name"},
		)
		if !resReqBodyName.Complete || !hasKey(resReqBodyName, "body.name", "Alice", true) || hasKey(resReqBodyName, "body.items[].name", "Widget", true) {
			t.Fatalf("S4.3: request.body.name must not broaden to items[].name: %+v", resReqBodyName.Keys)
		}

		// S4.2: whole-body non-IsWHOField kinds (pan/card/dob/custom) MUST NOT be silently dropped;
		// bare whole-body label without kind ("body" / "memcached") MUST fail closed.
		resPan := ExtractJSONWHOPlaces([]byte(`{"pan":"ABCDE1234F"}`), JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "pan: memcached"})
		if !resPan.Complete || !hasKey(resPan, "body.pan", "ABCDE1234F", true) {
			t.Fatalf("S4.2: pan: memcached must extract body.pan as Who=true: %+v", resPan)
		}
		for _, bareWhole := range []string{"body", "memcached"} {
			if r := ExtractJSONWHOPlaces([]byte(`{"pan":"ABCDE1234F"}`), JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: bareWhole}); r.Complete {
				t.Fatalf("S4.2: bare whole-body label %q without kind must return Complete=false, got %+v", bareWhole, r)
			}
		}

		// S4.2: "email: memcached" on {"mail":"fake@shop.test"} with PlaceMatcher must NOT drop mail from both Keys & MarkedFields.
		mMem := &models.Mock{
			Name:  "m-mem",
			Kind:  models.Kind("Memcached"),
			Noise: []string{"^fake@shop\\.test$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": "email: memcached",
				},
			},
		}
		resMemMail := ExtractJSONWHOPlaces([]byte(`{"mail":"fake@shop.test","customer_id":"cust-1"}`), JSONWHOExtractOptions{
			PathPrefix:   "body",
			PlaceMatcher: mocknoise.NewRequestPlaceMatcher(mMem),
			PIIFieldsRaw: "email: memcached",
		})
		if !resMemMail.Complete || (!hasKey(resMemMail, "body.mail", "fake@shop.test", true) && !hasMark(resMemMail, "body.mail")) {
			t.Fatalf("S4.2: PlaceMatcher-masked body.mail must not be silently dropped from both Keys & MarkedFields: %+v", resMemMail)
		}

		// S4.2: SQS real envelope {"QueueUrl":"q","MessageBody":"{\"email\":\"alice@shop.test\"}"}
		resSQSEnv := ExtractJSONWHOPlaces(
			[]byte(`{"QueueUrl":"https://sqs/q","MessageBody":"{\"mail\":\"alice@shop.test\",\"email\":\"alice@shop.test\"}"}`),
			JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: request.body.MessageBody"},
		)
		if !resSQSEnv.Complete || (!hasKey(resSQSEnv, "body.messagebody.email", "alice@shop.test", true) && !hasMark(resSQSEnv, "body.messagebody")) {
			t.Fatalf("S4.2: SQS MessageBody inner JSON must be extracted or marked: %+v", resSQSEnv)
		}

		// S4.3: httpreq.body.mail matches; http.response.body.mail & cursor.firstBatch[] skipped.
		resHTTPReq := ExtractJSONWHOPlaces(
			[]byte(`{"mail":"alice@shop.test","custom_resp":"r1"}`),
			JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: httpreq.body.mail, custom_resp: http.response.body.custom_resp"},
		)
		if !resHTTPReq.Complete || !hasKey(resHTTPReq, "body.mail", "alice@shop.test", true) || hasKey(resHTTPReq, "body.custom_resp", "r1", true) {
			t.Fatalf("S4.3: httpreq/http.response handling failed: %+v", resHTTPReq)
		}
		resMongoResp := ExtractJSONWHOPlaces(
			[]byte(`{"filter":{"mail":"mongo@shop.test"},"cursor":{"firstBatch":[{"custom_reply":"resp-only"}]}}`),
			JSONWHOExtractOptions{PIIFieldsRaw: "email: mongo.filter.mail, custom_reply: cursor.firstBatch[].custom_reply"},
		)
		if !resMongoResp.Complete || !hasKey(resMongoResp, "filter.mail", "mongo@shop.test", true) || hasKey(resMongoResp, "cursor.firstbatch[].custom_reply", "resp-only", true) {
			t.Fatalf("S4.3: Mongo filter vs response cursor.firstBatch[] failed: %+v", resMongoResp)
		}

		// S4.4: concrete array index marks (body.items[0].email, body.matrix[0][1], hbase.cellBlock[0].value).
		// Per 15 #1, index-free matching marks ONLY body.items[].email
		// (never over-broadening to body.items[] which would poison sibling fields).
		resArrMark := ExtractJSONWHOPlaces(
			[]byte(`{"items":[{"email":"masked@example.com"},{"email":"alice@example.com"}]}`),
			JSONWHOExtractOptions{PathPrefix: "body", MarkedFields: map[string]struct{}{"body.items[0].email": {}}},
		)
		if !resArrMark.Complete || !hasMark(resArrMark, "body.items[].email") || hasKey(resArrMark, "body.items[].email", "masked@example.com", true) {
			t.Fatalf("S4.4: concrete array index mark body.items[0].email must mark body.items[].email and exclude masked element: %+v", resArrMark)
		}
		resMatIdx := ExtractJSONWHOPlaces(
			[]byte(`{"matrix":[["x","alice@example.com"]]}`),
			JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: body.matrix[0][1]"},
		)
		if !resMatIdx.Complete || !hasKey(resMatIdx, "body.matrix[][]", "alice@example.com", true) {
			t.Fatalf("S4.4: concrete 2D index PII body.matrix[0][1] must match: %+v", resMatIdx)
		}
		resHBaseIdx := ExtractJSONWHOPlaces(
			[]byte(`{"cellBlock":[{"value":"4111-2222-3333-4444"}]}`),
			JSONWHOExtractOptions{PIIFieldsRaw: "card: hbase.cellBlock[0].value"},
		)
		if !resHBaseIdx.Complete || !hasKey(resHBaseIdx, "cellblock[].value", "4111-2222-3333-4444", true) {
			t.Fatalf("S4.4: hbase.cellBlock[0].value must match: %+v", resHBaseIdx)
		}

		// T1: 17-protocol non-IsWHOField ("mail"/"pan") table proving parseJSONWHOPIIFields is genuinely exercised.
		protoRows := []struct {
			proto     string
			piiFields string
			body      string
			wantField string
			wantVal   string
		}{
			{"01_http", "email: http.body.mail", `{"mail":"p01@shop.test"}`, "body.mail", "p01@shop.test"},
			{"02_http2", "email: http2.body.mail", `{"mail":"p02@shop.test"}`, "body.mail", "p02@shop.test"},
			{"03_grpc", "email: grpc.body.mail", `{"mail":"p03@shop.test"}`, "body.mail", "p03@shop.test"},
			{"04_generic", "pan: generic", `{"pan":"PAN-04"}`, "body.pan", "PAN-04"},
			{"05_mysql", "email: mysql.p1.mail", `{"mail":"p05@shop.test"}`, "body.mail", "p05@shop.test"},
			{"06_mongo", "email: mongo.filter.mail", `{"filter":{"mail":"p06@shop.test"}}`, "body.filter.mail", "p06@shop.test"},
			{"07_postgres", "email: postgres.tag.mail", `{"tag":{"mail":"p07@shop.test"}}`, "body.tag.mail", "p07@shop.test"},
			{"08_postgresv2", "email: postgresv2.tag.mail", `{"tag":{"mail":"p08@shop.test"}}`, "body.tag.mail", "p08@shop.test"},
			{"09_postgresv3", "email: postgresv3.tag.mail", `{"tag":{"mail":"p09@shop.test"}}`, "body.tag.mail", "p09@shop.test"},
			{"10_redis", "email: redis.mail", `{"mail":"p10@shop.test"}`, "body.mail", "p10@shop.test"},
			{"11_kafka", "email: kafka.body.topics[0].partitions[2].recordBatches[1].records[0].value.mail", `{"mail":"p11@shop.test"}`, "body.mail", "p11@shop.test"},
			{"12_pulsar", "email: pulsar.payloadData.mail", `{"mail":"p12@shop.test"}`, "body.mail", "p12@shop.test"},
			{"13_sqs", "pan: request.body.MessageBody", `{"pan":"PAN-13"}`, "body.pan", "PAN-13"},
			{"14_memcached", "pan: memcached", `{"pan":"PAN-14"}`, "body.pan", "PAN-14"},
			{"15_couchbase", "pan: couchbase", `{"pan":"PAN-15"}`, "body.pan", "PAN-15"},
			{"16_aerospike", "pan: aerospike.meta.raw_body", `{"pan":"PAN-16"}`, "body.pan", "PAN-16"},
			{"17_zookeeper", "pan: zookeeper", `{"pan":"PAN-17"}`, "body.pan", "PAN-17"},
		}
		for _, tc := range protoRows {
			t.Run("proto_"+tc.proto, func(t *testing.T) {
				r := ExtractJSONWHOPlaces([]byte(tc.body), JSONWHOExtractOptions{
					PathPrefix:   "body",
					PIIFieldsRaw: tc.piiFields,
				})
				if !r.Complete || !hasKey(r, tc.wantField, tc.wantVal, true) {
					t.Fatalf("%s failed: got %+v", tc.proto, r)
				}
			})
		}

		// MatchNoiseFieldPath extra L-A / L-B assertions.
		if !mocknoise.MatchNoiseFieldPath("sqs.request.body.MessageBody.email", "body.email") {
			t.Fatalf("expected MatchNoiseFieldPath(sqs.request.body.MessageBody.email, body.email) = true")
		}
		if !mocknoise.MatchNoiseFieldPath("body.query", "query") {
			t.Fatalf("expected MatchNoiseFieldPath(body.query, query) = true")
		}
		if mocknoise.MatchNoiseFieldPath("body", "header.body") {
			t.Fatalf("expected MatchNoiseFieldPath(body, header.body) = false")
		}
	})

	// Mirror S5 + Dedup S4: filter {field, value} objects with array value (both orders),
	// object value, bool value (never WHO), duplicate fields, value:"" PlaceMatcher, value:null.
	t.Run("MirrorS5_DedupS4_filter_pairs_arrays_objects_bools_dups_empty_null", func(t *testing.T) {
		body := []byte(`{
			"filters":[
				{"field":"customer_id","value":["c1","c2"]},
				{"value":["c3","c4"],"field":"customer_id"},
				{"field":"email_verified","value":true},
				{"value":false,"field":"user_active"},
				{"field":"account_id","value":{"$in":["a1","a2"]}},
				{"name":"customer_id","key":"tenant_id","value":"c-multi"}
			]
		}`)
		res := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{PathPrefix: "body"})
		if !res.Complete {
			t.Fatalf("S5: expected Complete=true, got %+v", res)
		}
		for _, want := range []string{"c1", "c2", "c3", "c4"} {
			if !hasKey(res, "body.filters[].customer_id[]", want, true) {
				t.Fatalf("S5: missing array filter WHO value %q: %+v", want, res.Keys)
			}
		}
		if hasKey(res, "body.filters[].email_verified", "true", true) || hasKey(res, "body.filters[].user_active", "false", true) {
			t.Fatalf("S5: bool filter value must NOT be emitted as WHO: %+v", res.Keys)
		}
		if !hasMark(res, "body.filters[].account_id") {
			t.Fatalf("S5: nested object filter value must mark body.filters[].account_id: %+v", res.MarkedFields)
		}
		if !hasKey(res, "body.filters[].customer_id", "c-multi", true) || !hasKey(res, "body.filters[].tenant_id", "c-multi", true) {
			t.Fatalf("S5: duplicate name/key filter fields must both emit: %+v", res.Keys)
		}
		// Conflicting duplicate value + null fails closed via leftOut (Complete=false).
		resNullConflict := ExtractJSONWHOPlaces(
			[]byte(`{"filters":[{"field":"customer_id","value":"c-stale","value":null}]}`),
			JSONWHOExtractOptions{PathPrefix: "body"},
		)
		if resNullConflict.Complete {
			t.Fatalf("S5: conflicting value + null must fail closed via leftOut (Complete=false): %+v", resNullConflict)
		}
	})

	// T3: concurrent -race with shared RequestPlaceMatcher + MarkedFields + TreatPIIMaskedWHOAsMarked=true.
	t.Run("T3_concurrent_shared_place_matcher_and_treat_pii_masked_as_marked", func(t *testing.T) {
		m := &models.Mock{
			Name:  "m-shared-rpm",
			Kind:  models.HTTP,
			Noise: []string{"^fake@shop\\.test$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:test",
					"keployPIIFields": "email: body.email",
					"keployPIINoise":  "1",
				},
			},
		}
		rpm := mocknoise.NewRequestPlaceMatcher(m)
		marked := map[string]struct{}{"body.phone": {}}
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := ExtractJSONWHOPlaces([]byte(`{"email":"fake@shop.test","phone":"555","customer_id":"cust-ok"}`), JSONWHOExtractOptions{
					PathPrefix:                "body",
					PlaceMatcher:              rpm,
					PIIFieldsRaw:              "email: body.email",
					MarkedFields:              marked,
					TreatPIIMaskedWHOAsMarked: true,
				})
				if !r.Complete || !hasMark(r, "body.email") || !hasMark(r, "body.phone") || !hasKey(r, "body.customer_id", "cust-ok", true) {
					t.Errorf("concurrent TreatPIIMaskedWHOAsMarked failed: %+v", r)
				}
			}()
		}
		wg.Wait()
	})

	// duplicate recording name MUST NOT hide facts
	// (two recordings -> two facts, always: Query must NOT falsely refuse the
	// second recording's WHO value, TotalRecordings==2, EarlierTest preserved,
	// while NarrowByWho still returns UNKNOWN via hasDuplicateName).
	t.Run("CC1_L1_duplicate_recording_name_never_hides_second_recording_facts", func(t *testing.T) {
		db := newShapeRefusalStructuralTestDB()
		recs := []*models.Mock{
			{Name: "dup-rec", Kind: models.HTTP},
			{Name: "dup-rec", Kind: models.HTTP},
		}
		call := 0
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/dup-name",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range recs {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				call++
				if call == 1 {
					return ShapeRefusalRecordingFacts{
						Name: m.Name,
						Keys: []ShapeRefusalKey{{Field: "body.email", Value: "alice@shop.test", Who: true}},
					}
				}
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					EarlierTest: true,
					Keys:        []ShapeRefusalKey{{Field: "body.email", Value: "bob@shop.test", Who: true}},
				}
			},
		})
		if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
			t.Fatalf("L1: build failed: %+v", res)
		}
		// Second recording's WHO ("bob@shop.test") MUST NOT be falsely refused!
		qBob := res.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "bob@shop.test", Who: true}}, true, nil)
		if qBob.Outcome == ShapeRefusalDefinitelyNone {
			t.Fatalf("L1: duplicate recording name hid second recording's WHO and caused false refusal: %+v", qBob)
		}
		sum := res.Index.Summary()
		if sum.TotalRecordings != 2 || !sum.HasEarlierTest || sum.AllWhoDistinct {
			t.Fatalf("L1: expected TotalRecordings=2, HasEarlierTest=true, AllWhoDistinct=false, got %+v", sum)
		}
		nBob := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "bob@shop.test", Who: true}}, nil)
		if nBob.Outcome != ShapeRefusalUndecided || !nBob.SeenInEarlierTest {
			t.Fatalf("L1: NarrowByWho must stay Undecided with SeenInEarlierTest=true on duplicate name, got %+v", nBob)
		}
	})

	// Half 2 bookkeeping (>256 distinct WHO field names)
	// MUST NOT push Half 1's index into TooMany; Half 1 Query stays Complete and
	// refuses never-recorded WHO fast while Half 2 NarrowByWho degrades cleanly to UNKNOWN.
	t.Run("CC1_L2_half2_bookkeeping_never_caps_half1_index", func(t *testing.T) {
		db := newShapeRefusalStructuralTestDB()
		recs := make([]*models.Mock, 300)
		for i := range recs {
			recs[i] = &models.Mock{Name: fmt.Sprintf("rec-%03d", i), Kind: models.HTTP}
		}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/half2-cap-isolation",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range recs {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					EarlierTest: true,
					Keys: []ShapeRefusalKey{
						{Field: "body.email", Value: "cust-" + m.Name + "@shop.test", Who: true},
						{Field: "body.who_extra_" + m.Name, Value: "v-" + m.Name, Who: true},
					},
				}
			},
		})
		if res.Status != ShapeRefusalBuildComplete || res.Index == nil {
			t.Fatalf("L2: >256 WHO field names pushed Half 1 into %v instead of staying Complete", res.Status)
		}
		qStranger := res.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "stranger@evil.test", Who: true}}, true, nil)
		if qStranger.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("L2: Half 1 must still refuse never-recorded WHO when Half 2 bookkeeping caps, got %+v", qStranger)
		}
		nKnown := res.Index.NarrowByWho([]ShapeRefusalKey{{Field: "body.email", Value: "cust-rec-000@shop.test", Who: true}}, nil)
		if nKnown.Outcome != ShapeRefusalUndecided {
			t.Fatalf("L2: Half 2 must degrade cleanly to Undecided when Half 2 bookkeeping caps, got %+v", nKnown)
		}
	})
}
