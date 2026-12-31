package mocknoise

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMaybeSamePlace_AllFourSAndPositionalIndexIsolationTable(t *testing.T) {
	rows := []struct {
		name  string
		mark  string
		place string
		want  bool
	}{
		// --- Core number subsequence examples ---
		{"num_subseq_1_2_in_1_0_2_0", "1.2", "1.0.2.0", true},
		{"num_subseq_1_0_2_0_vs_1_2", "1.0.2.0", "1.2", true},
		{"num_subseq_2_in_2_3", "2", "2.3", true},
		{"num_subseq_1_2_not_in_1_3", "1.2", "1.3", false},
		{"num_subseq_1_in_2_1_too_wide_ok", "body.1", "body.2.1", true},
		{"num_only_first_num_matches_1_2_vs_1_0_2_0", "body.1.2", "body.1.0.2.0", true},
		{"num_only_first_num_matches_2_vs_2_3", "body.2", "body.2.3", true},
		{"num_empty_fits_any", "items[].email", "items[3].email", true},
		{"num_any_fits_empty", "items[3].email", "items[].email", true},

		// --- All 4 [S] examples from LearnServe R4 (prior revision) ---
		{"case_s1_grpc_body_2_vs_body_2_arr", "grpc.body.2", "body.2[]", true},
		{"case_s1_grpc_body_2_vs_2", "grpc.body.2", "2", true},
		{"case_s1_grpc_body_2_vs_3_clear", "grpc.body.2", "3", false},
		{"case_s1_grpc_body_2_3_vs_body_2_3_0", "grpc.body.2.3", "body.2.3[0]", true},
		{"case_s1_grpc_body_2_3_vs_body_2_arr_3_arr", "grpc.body.2.3", "body.2[].3[]", true},
		{"case_s1_grpc_body_2_3_vs_2_4_clear", "grpc.body.2.3", "2.4", false},
		{"case_s1_grpc_body_1_0_2_0_vs_body_1_arr_2_arr", "grpc.body.1[0].2[0]", "body.1[].2[]", true},
		{"case_s1_http_body_1_0_2_0_vs_body_1_arr_2_arr", "http.body.1[0].2[0]", "body.1[].2[]", true},
		{"case_s1_grpcreq_body_1_0_2_0_vs_body_1_arr_2_arr", "grpcreq.body.1[0].2[0]", "body.1[].2[]", true},
		{"case_s1_kafka_value_1_0_2_0_vs_body_1_arr_2_arr", "kafka.body.topics[].partitions[].recordBatches[].records[].value.1[0].2[0]", "body.1[].2[]", true},
		{"case_s1_pulsar_payloadData_1_0_2_0_vs_body_1_arr_2_arr", "pulsar.payloadData.1[0].2[0]", "body.1[].2[]", true},
		{"case_s1_sqs_MessageBody_1_0_2_0_vs_body_1_arr_2_arr", "sqs.MessageBody.1[0].2[0]", "body.1[].2[]", true},
		{"case_s2_body_headers_1_value_vs_arr", "body.headers.1.value", "body.headers[].value", true},
		{"case_s2_body_headers_1_value_vs_bracket_1", "body.headers.1.value", "body.headers[1].value", true},
		{"case_s2_body_1_1_3_vs_body_1_arr_3", "body.1.1.3", "body.1[].3", true},
		{"case_s2_body_0_0_vs_body_arr_arr", "body[0][0]", "body[][]", true},
		{"case_s2_body_1_2_vs_body_dot_arr_arr", "body.1.2", "body.[][]", true},
		{"case_s2_body_0_0_a_v_vs_body_arr_arr_a_v", "body[0][0].a.v", "body[][].a.v", true},
		{"case_s3_body_body_vs_body_body_arr", "body.body", "body.body[]", true},
		{"case_s3_body_body_0_vs_body_body", "body.body[0]", "body.body", true},
		{"case_s3_body_0_0_with_list_body_arr", "body[0][0]", "body.body[]", true},
		{"case_s3_body_body_0_vs_body_0_0", "body.body[0]", "body[0][0]", true},
		{"case_s3_body_body_covers_body_email_any_depth_env", "body.body", "body.email", true},
		{"case_s4_unrooted_items_0_v_vs_wrapper_items_arr_v", "items[0].v", "body.wrapper.items[].v", true},

		// --- All 24 rows from positional_index_isolation_test.go (masked=true, neighbour=false) ---
		{"pos_01_http_path_1_masked", "http.path.1", "path.1", true},
		{"pos_01_http_path_1_clear_2", "http.path.1", "path.2", false},
		{"pos_02_http2_path_1_masked", "http2.path.1", "path.1", true},
		{"pos_02_http2_path_1_clear_2", "http2.path.1", "path.2", false},
		{"pos_03_grpc_body_2_masked", "grpc.body.2", "2", true},
		{"pos_03_grpc_body_2_clear_3", "grpc.body.2", "3", false},
		{"pos_04_grpc_body_2_3_masked", "grpc.body.2.3", "2.3", true},
		{"pos_04_grpc_body_2_3_clear_2_4", "grpc.body.2.3", "2.4", false},
		{"pos_05_grpc_msg_2_masked", "grpc.msg.2", "msg.2", true},
		{"pos_05_grpc_msg_2_clear_3", "grpc.msg.2", "msg.3", false},
		{"pos_06_generic_param_1_masked", "generic.param.1", "param.1", true},
		{"pos_06_generic_param_1_clear_2", "generic.param.1", "param.2", false},
		{"pos_07_mysql_body_params_1_val_masked", "mysql.body.parameters.1.value", "body.parameters.1.value", true},
		{"pos_07_mysql_body_params_1_val_clear_2", "mysql.body.parameters.1.value", "body.parameters.2.value", false},
		{"pos_08_mysql_body_params_0_masked", "mysql.body.parameters.0", "body.parameters.0", true},
		{"pos_08_mysql_body_params_0_clear_1", "mysql.body.parameters.0", "body.parameters.1", false},
		{"pos_09_mongo_args_1_masked", "mongo.args.1", "args.1", true},
		{"pos_09_mongo_args_1_clear_2", "mongo.args.1", "args.2", false},
		{"pos_10_postgres_bind_1_masked", "postgres.bind.1", "bind.1", true},
		{"pos_10_postgres_bind_1_clear_2", "postgres.bind.1", "bind.2", false},
		{"pos_11_postgresv2_bind_1_masked", "postgresv2.bind.1", "bind.1", true},
		{"pos_11_postgresv2_bind_1_clear_2", "postgresv2.bind.1", "bind.2", false},
		{"pos_12_postgresv3_bind_1_masked", "postgresv3.bind.1", "bind.1", true},
		{"pos_12_postgresv3_bind_1_clear_2", "postgresv3.bind.1", "bind.2", false},
		{"pos_13_redis_key_seg_1_masked", "key.seg.1", "key.seg.1", true},
		{"pos_13_redis_key_seg_1_clear_0", "key.seg.1", "key.seg.0", false},
		{"pos_14_redis_args_1_masked", "redis.args.1", "args.1", true},
		{"pos_14_redis_args_1_clear_2", "redis.args.1", "args.2", false},
		{"pos_15_redis_hset_3_masked", "redis.HSET.3", "HSET.3", true},
		{"pos_15_redis_hset_3_clear_1", "redis.HSET.3", "HSET.1", false},
		{"pos_16_kafka_args_1_masked", "kafka.body.topics[].partitions[].recordBatches[].records[].value.args.1", "args.1", true},
		{"pos_16_kafka_args_1_clear_2", "kafka.body.topics[].partitions[].recordBatches[].records[].value.args.1", "args.2", false},
		{"pos_17_pulsar_args_1_masked", "pulsar.payloadData.args.1", "args.1", true},
		{"pos_17_pulsar_args_1_clear_2", "pulsar.payloadData.args.1", "args.2", false},
		{"pos_18_sqs_param_1_masked", "sqs.MessageBody.param.1", "param.1", true},
		{"pos_18_sqs_param_1_clear_2", "sqs.MessageBody.param.1", "param.2", false},
		{"pos_19_memcached_key_seg_1_masked", "memcached.key.seg.1", "key.seg.1", true},
		{"pos_19_memcached_key_seg_1_clear_2", "memcached.key.seg.1", "key.seg.2", false},
		{"pos_20_couchbase_key_seg_1_masked", "couchbase.key.seg.1", "key.seg.1", true},
		{"pos_20_couchbase_key_seg_1_clear_2", "couchbase.key.seg.1", "key.seg.2", false},
		{"pos_21_aerospike_bin_1_masked", "aerospike.bin.1", "bin.1", true},
		{"pos_21_aerospike_bin_1_clear_2", "aerospike.bin.1", "bin.2", false},
		{"pos_22_zookeeper_path_1_masked", "zookeeper.path.1", "path.1", true},
		{"pos_22_zookeeper_path_1_clear_2", "zookeeper.path.1", "path.2", false},
		{"pos_23_hbase_col_1_masked", "hbase.col.1", "col.1", true},
		{"pos_23_hbase_col_1_clear_2", "hbase.col.1", "col.2", false},
		{"pos_24_dns_label_1_masked", "dns.label.1", "label.1", true},
		{"pos_24_dns_label_1_clear_2", "dns.label.1", "label.2", false},
		{"pos_arr_wildcard_items_0_contact", "request.body.items[].contact", "items[0].contact", true},
		{"pos_arr_wildcard_items_2_contact", "request.body.items[].contact", "items.2.contact", true},
		{"pos_arr_wildcard_sibling_customer_clear", "request.body.items[].contact", "items[0].customer", false},

		// --- Envelope boundaries, filter arrays, bare leaves, and scoped wildcards ---
		{"env_whole_body_covers_email", "body", "body.email", true},
		{"env_request_body_covers_email", "request.body", "body.email", true},
		{"env_body_trailing_dot_covers_email", "body.", "body.email", true},
		{"env_bare_query_matches_body_query", "query", "body.query", true},
		{"env_body_query_matches_bare_query", "body.query", "query", true},
		{"env_rooted_body_name_not_items_name", "body.name", "body.items[].name", false},
		{"env_unrooted_email_matches_items_email", "email", "body.items[].email", true},
		{"env_scoped_wildcard_header_match", "header.x-request-*", "header.x-request-id", true},
		{"env_scoped_wildcard_header_not_email", "header.x-request-*", "body.email", false},
		{"env_nested_body_wildcard_child", "body.body.*", "body.body.trace", true},
		{"filter_array_mark_covers_bracket_field", "body.filters[0].customer_id", "body.filters[].customer_id[]", true},
		{"items_0_email_covers_unindexed_items_arr_email", "body.items[0].email", "body.items[].email", true},
		{"items_0_email_not_sibling_customer_id", "body.items[0].email", "body.items[].customer_id", false},
		{"items_0_email_not_items_1_email", "body.items[0].email", "body.items[1].email", false},
		{"protobuf_body_1_email_not_body_2_email", "body.1.email", "body.2.email", false},

		// --- All 4 R1 findings (B1-B4) + cases ---
		{"r2_B1_body_arr_covers_body_arr_email", "body[]", "body[].email", true},
		{"r2_B1_body_0_covers_body_arr_email", "body[0]", "body[].email", true},
		{"r2_B1_body_0_covers_body_0_email", "body[0]", "body[0].email", true},
		{"r2_B1_body_0_not_body_1_email", "body[0]", "body[1].email", false},
		{"r2_B2_body_messagebody_covers_inner_email", "body.messagebody", "body.messagebody.email", true},
		{"r2_B2_body_messagebody_covers_body_email", "body.messagebody", "body.email", true},
		{"r2_B2_payload_email_covers_body_email", "payload.email", "body.email", true},
		{"r2_B2_value_email_covers_body_email", "value.email", "body.email", true},
		{"r2_B2_bins_email_covers_body_email", "bins.email", "body.email", true},
		{"r2_B2_response_body_email_covers_body_email", "response.body.email", "body.email", true},
		{"r2_B3_star_segment_items_star_email", "body.items.*.email", "body.items[0].email", true},
		{"r2_B3_star_segment_items_star_email_dot", "body.items.*.email", "body.items.2.email", true},
		{"r2_B3_star_bracket_items_star_email", "body.items[*].email", "body.items[3].email", true},
		{"r2_B3_items_arr_star_covers_child", "items[].*", "items[0].email", true},
		{"r2_B3_items_arr_star_covers_elem", "items[].*", "items[0]", true},
		{"r2_B4_body_1_2_covers_body_1_0_2_0", "body.1.2", "body.1.0.2.0", true},
		{"r2_B4_body_2_covers_body_2_3", "body.2", "body.2.3", true},
		{"r2_B4_body_0_bracket_vs_body_1_dotted", "body[0]", "body.1", false},
		{"r2_B4_body_0_bracket_vs_body_1_0_dotted", "body[0]", "body.1.0", true},
		{"r2_meta_value_name_not_items_name", "body.meta.value.name", "body.items[].name", false},
		{"r2_body_meta_not_whole_body", "body.meta", "body.email", false},
		{"r2_body_data_not_whole_body", "body.data", "body.email", false},
		{"r2_aerospike_meta_raw_body_covers_email", "aerospike.meta.raw_body", "body.email", true},
		{"r2_body_arr_covers_body", "body[]", "body", true},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		})
	}
}

func TestMaybeSamePlace39ffa58eTwoS(t *testing.T) {
	rows := []struct {
		name  string
		mark  string
		place string
		want  bool
	}{
		// S1a: Kafka Produce records[].headers[].value.* / key.*
		{"r3_S1a_kafka_headers_value_items", "kafka.body.topics[].partitions[].recordBatches[].records[].headers[].value.items[0].v", "body.items[].v", true},
		{"r3_S1a_kafka_headers_value_proto_nums", "kafka.body.topics[].partitions[].recordBatches[].records[].headers[].value.1[0].2[0]", "body.1[].2[]", true},
		{"r3_S1a_kafka_headers_key_items", "kafka.body.topics[].partitions[].recordBatches[].records[].headers[].key.items[0].v", "body.items[].v", true},
		{"r3_S1a_kafka_headers_value_sibling_clear", "kafka.body.topics[].partitions[].recordBatches[].records[].headers[].value.items[0].email", "body.items[].customer_id", false},
		// S1b: inner *.body.* wrapper after Kafka/Pulsar/SQS envelopes
		{"r3_S1b_kafka_value_body_items", "kafka.body.topics[].partitions[].recordBatches[].records[].value.body.items[0].v", "body.items[].v", true},
		{"r3_S1b_pulsar_payloadData_body_items", "pulsar.payloadData.body.items[0].v", "body.items[].v", true},
		{"r3_S1b_sqs_MessageBody_body_items", "sqs.MessageBody.body.items[0].v", "body.items[].v", true},
		{"r3_S1b_body_body_matches_body_body", "body.body", "body.body", true},
		// S2: unrooted JSON array fields named headers/query match body.headers[]/query[]
		{"r3_S2_unrooted_headers_bracket_array", "headers[0].value", "body.headers[].value", true},
		{"r3_S2_unrooted_headers_empty_bracket_array", "headers[].value", "body.headers[].value", true},
		{"r3_S2_unrooted_headers_dot_index", "headers.1.value", "body.headers[].value", true},
		{"r3_S2_unrooted_query_bracket_array", "query[0].v", "body.query[].v", true},
		{"r3_S2_unrooted_query_dot_index", "query.0.v", "body.query[].v", true},
		// Non-regression: distinct field names still do not match
		{"r3_S2_header_auth_not_body_email", "header.authorization", "body.email", false},
		{"r3_S2_headers_xtoken_not_body_email", "headers.x-token", "body.email", false},
		{"r3_S2_query_token_not_body_email", "query.token", "body.email", false},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		})
	}
}

func TestMaybeSamePlace51ea1d38_S1S2S3(t *testing.T) {
	rows := []struct {
		name  string
		mark  string
		place string
		want  bool
	}{
		// S1: bracketed header/query names & wildcards must match HTTP header/query envelopes
		{"r4_S1_header_star_matches_header_auth", "header[*]", "header.authorization", true},
		{"r4_S1_headers_star_matches_header_auth", "headers[*]", "header.authorization", true},
		{"r4_S1_query_star_matches_query_token", "query[*]", "query.token", true},
		{"r4_S1_query_star_matches_url_query_token", "query[*]", "url.query.token", true},
		{"r4_S1_header_bracket_auth_matches_header_auth", "header[authorization]", "header.authorization", true},
		{"r4_S1_http_header_bracket_auth_matches_header_auth", "http.header[authorization]", "header.authorization", true},
		{"r4_S1_headers_bracket_xtoken_matches_header_xtoken", "headers[x-token]", "header.x-token", true},
		{"r4_S1_headers_dot_xtoken_matches_bracket", "headers.x-token", "headers[x-token]", true},
		{"r4_S1_query_bracket_token_matches_url_query_token", "query[token]", "url.query.token", true},
		{"r4_S1_url_query_bracket_token_matches_query_bracket", "url.query[token]", "query[token]", true},
		// S3: query vs url.query symmetric parity
		{"r4_S3_query_0_matches_url_query_0", "query.0", "url.query.0", true},
		{"r4_S3_url_query_0_matches_query_0", "url.query.0", "query.0", true},
		{"r4_S3_request_query_0_matches_url_query_0", "request.query.0", "url.query.0", true},
		{"r4_S3_query_0_v_matches_url_query_0_v", "query[0].v", "url.query[0].v", true},
		{"r4_S3_url_query_0_v_matches_query_0_v", "url.query[0].v", "query[0].v", true},
		{"r4_S3_query_arr_matches_url_query", "query[]", "url.query", true},
		// L2: whole header/headers/query marks still cover unrooted array forms
		{"r4_L2_whole_header_covers_header_0_val", "header", "header[0].value", true},
		{"r4_L2_whole_headers_covers_headers_1_val", "headers", "headers.1.value", true},
		{"r4_L2_whole_query_covers_query_0_v", "query", "query.0.v", true},
		// T1: malformed empty path never panics and returns false
		{"r4_T1_malformed_empty", "", "body.email", false},
		{"r4_T1_malformed_empty_place", "body.email", "", false},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		})
	}
	// Malformed unclosed brackets must never panic.
	_ = MaybeSamePlace("headers[", "body.headers[].value")
	_ = MaybeSamePlace("query[", "body.query[].v")
	_ = MaybeSamePlace("records[", "body.email")
}

func TestMaybeSamePlace_R5_NonHTTPBodyHeaderQuery(t *testing.T) {
	rows := []struct {
		name  string
		mark  string
		place string
		want  bool
	}{
		// non-HTTP protocol roots (generic, mongo, redis) emit body fields named header(s)/query with []
		{"r5_S1_generic_headers_arr_val", "generic.headers[].value", "body.headers[].value", true},
		{"r5_S1_generic_headers_idx_val", "generic.headers[0].value", "body.headers[].value", true},
		{"r5_S1_mongo_query_arr_email", "mongo.query[].email", "body.query[].email", true},
		{"r5_S1_mongo_query_idx_email", "mongo.query[0].email", "body.query[].email", true},
		{"r5_S1_redis_headers_arr_token", "redis.headers[].token", "body.headers[].token", true},
		// dotted non-HTTP body fields named header(s)/query
		{"r5_L1_mongo_query_dotted_email", "mongo.query.email", "body.query.email", true},
		{"r5_L1_generic_headers_dotted_val", "generic.headers.value", "body.headers.value", true},
		{"r5_L1_postgres_header_dotted_email", "postgres.header.email", "body.header.email", true},
		// unrooted wildcard array headers[*].value / query[*].email
		{"r5_L2_headers_star_val", "headers[*].value", "body.headers[].value", true},
		{"r5_L2_query_star_email", "query[*].email", "body.query[].email", true},
		// sqs.MessageBody.body vs whole body
		{"r5_L3_sqs_messagebody_body_vs_body", "sqs.MessageBody.body", "body", true},
		// [x] ==.x two-form parity (Row 29) & any-depth envelope cut
		{"r5_parity_bracket_eq_dot_header", "header[authorization]", "header.authorization", true},
		{"r5_parity_bracket_eq_dot_body", "body[user][email]", "body.user.email", true},
		{"r5_parity_bracket_eq_dot_array", "items[0][contact]", "items.0.contact", true},
		{"r5_nonreg_kafka_headers_auth_matches_header", "kafka.headers.authorization", "header.authorization", true},
		{"r5_nonreg_generic_headers_val_not_header_auth", "generic.headers[].value", "header.authorization", false},
		{"r5_nonreg_header_star_matches_header_auth", "header[*]", "header.authorization", true},
		{"r5_nonreg_generic_headers_0_not_headers_1", "generic.headers[0].value", "body.headers[1].value", false},
		{"r5_nonreg_mongo_query_0_not_query_1", "mongo.query[0].email", "body.query[1].email", false},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		})
	}
}

func TestMaybeSamePlace1066f1d6_S1S2(t *testing.T) {
	t.Run("S1_LinearAllocAndTime_RepeatedLeadingEnvWords", func(t *testing.T) {
		m400 := strings.Repeat("body.", 400) + "a"
		p400 := strings.Repeat("body.", 400) + "b"
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if got := MaybeSamePlace(m400, p400); got {
			t.Fatalf("expected false for distinct leaves a vs b")
		}
		runtime.ReadMemStats(&after)
		allocBytes := after.TotalAlloc - before.TotalAlloc
		// O(N^2) allocates > 2.5 MiB for N=400; O(N) allocates < 256 KiB.
		if allocBytes > 512*1024 {
			t.Fatalf("S1: O(N^2) allocation on N=400 repeated leading env words: allocated %d bytes (limit 512 KiB)", allocBytes)
		}

		// Now verify N=10000 completes cleanly with bounded O(N) memory.
		m10k := strings.Repeat("body.", 10000) + "a"
		p10k := strings.Repeat("body.", 10000) + "b"
		runtime.GC()
		runtime.ReadMemStats(&before)
		if got := MaybeSamePlace(m10k, p10k); got {
			t.Fatalf("S1: expected false for N=10000 distinct leaves a vs b")
		}
		runtime.ReadMemStats(&after)
		alloc10k := after.TotalAlloc - before.TotalAlloc
		if alloc10k > 16*1024*1024 {
			t.Fatalf("S1: N=10000 allocated %d bytes (limit 16 MiB)", alloc10k)
		}
	})

	t.Run("S2_Form_L1_Data_L3_Star_And_Row29_Parity", func(t *testing.T) {
		rows := []struct {
			name  string
			mark  string
			place string
			want  bool
		}{
			// S2: form envelope word
			{"r6_S2_request_form_contact_vs_body_contact", "request.form.contact", "body.contact", true},
			{"r6_S2_request_form_contact_vs_contact", "request.form.contact", "contact", true},
			{"r6_S2_form_contact_vs_body_contact", "form.contact", "body.contact", true},
			{"r6_S2_form_contact_vs_contact", "form.contact", "contact", true},
			{"r6_S2_http_form_contact_vs_body_contact", "http.form.contact", "body.contact", true},
			{"r6_S2_body_contact_vs_form_contact", "body.contact", "form.contact", true},
			{"r6_S2_form_contact_not_other_field", "request.form.contact", "body.amount", false},
			// L1: data envelope word (while bare body.data != body.email stays false)
			{"r6_L1_body_data_email_vs_body_email", "body.data.email", "body.email", true},
			{"r6_L1_data_email_vs_body_email", "data.email", "body.email", true},
			{"r6_L1_data_email_vs_email", "data.email", "email", true},
			{"r6_L1_request_data_email_vs_body_email", "request.data.email", "body.email", true},
			{"r6_L1_body_data_still_not_body_email", "body.data", "body.email", false},
			// L3: symmetric wildcard "*"
			{"r6_L3_body_email_vs_star", "body.email", "*", true},
			// Row 29 full two-form parity ([0] vs .0 vs [] vs [*] both directions + multi-layer env)
			{"r6_R29_generic_headers_0_vs_dot_0", "generic.headers[0].value", "body.headers.0.value", true},
			{"r6_R29_body_headers_dot_0_vs_generic_0", "body.headers.0.value", "generic.headers[0].value", true},
			{"r6_R29_mongo_query_0_vs_dot_0", "mongo.query[0].email", "body.query.0.email", true},
			{"r6_R29_body_query_dot_0_vs_mongo_0", "body.query.0.email", "mongo.query[0].email", true},
			{"r6_R29_items_dot_0_vs_bracket_star", "items.0.v", "items[*].v", true},
			{"r6_R29_items_bracket_star_vs_dot_0", "items[*].v", "items.0.v", true},
			{"r6_R29_multi_env_kafka_payload_headers", "kafka.body.payloadData.headers[0].value", "body.headers[].value", true},
			{"r6_R29_multi_env_req_body_url_query", "request.body.url.query.0.email", "query[0].email", true},
			{"r6_R29_malformed_headers_open", "headers[", "body.headers[].value", true},
			{"r6_R29_malformed_query_open", "query[", "body.query[].v", true},
			{"r6_R29_malformed_records_open", "records[", "body.email", false},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
					t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
				}
			})
		}
	})
}

func TestMaybeSamePlace96765cc7_S1S2(t *testing.T) {
	t.Run("S1_EnvListInductionEdge_MatchesExhaustive", func(t *testing.T) {
		rows := []struct {
			name  string
			mark  string
			place string
			want  bool
		}{
			// Exact mirror S1 regressions: len(m[i:])==1, len(m.nums)>0, !p.hasList
			{"r7_S1_request_query_0_vs_body_query_token", "request.query[0]", "body.query.token", true},
			{"r7_S1_http_body_0_vs_body_email", "http.body[0]", "body.email", true},
			{"r7_S1_request_form_0_vs_body_form_contact", "request.form[0]", "body.form.contact", true},
			{"r7_S1_body_header_0_vs_req_header_auth", "body.header[0]", "request.header.auth", true},
			// Non-regressions: distinct env words with numeric index and !p.hasList must stay false
			{"r7_S1_body_0_not_header_email", "body[0]", "header.email", false},
			{"r7_S1_query_0_not_header_auth", "query[0]", "header.auth", false},
			{"r7_S1_request_query_0_not_request_header_auth", "request.query[0]", "request.header.auth", false},
			{"r7_S1_form_0_not_header_email", "form[0]", "header.email", false},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
					t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
				}
			})
		}

		// Exhaustive differential check: maybeSeqFits must match brute-force (i, j)
		// across [0..m.maxCut] x [0..p.maxCut] for all combinations of env words and list tokens.
		exhaustive := func(m, p maybeSeq) bool {
			if !numsCompatible(m.nums, p.nums) {
				return false
			}
			for i := 0; i <= m.maxCut; i++ {
				for j := 0; j <= p.maxCut; j++ {
					if maybeSliceFits(m.words[i:], m.baseHadEnv || i > 0, m, p.words[j:], p) {
						return true
					}
				}
			}
			return false
		}
		samples := []string{
			"body[0]", "http.body[0]", "request.query[0]", "request.form[0]",
			"request.query[0].token", "body.query.token", "body.email", "header.email",
			"body.form.contact", "request.header.auth", "body.items[0].email",
			"body.items[1].email", "body.items[].email", "body.data", "body.data.email",
			"body.meta", "body.meta.id", "query", "body.query", "form[0].x", "x",
		}
		for _, ms := range samples {
			mp := parseMaybePlace(ms)
			for _, ps := range samples {
				pp := parseMaybePlace(ps)
				for _, mseq := range mp.seqs {
					for _, pseq := range pp.seqs {
						got := maybeSeqFits(mseq, pseq)
						want := exhaustive(mseq, pseq)
						if got != want {
							t.Fatalf("differential mismatch mark=%q place=%q: maybeSeqFits=%v exhaustive=%v", ms, ps, got, want)
						}
					}
				}
			}
		}
	})

	t.Run("S2_LinearTime_AllThreePaths_MismatchAtNMinus2", func(t *testing.T) {
		const n = 20000
		const maxDur = 150 * time.Millisecond

		// Path 1 (contiguous match): sub = [body... a body], full = [body... b body ... c body]
		sub := "[0]." + strings.Repeat("body.", n) + "a.body"
		full := "[0]." + strings.Repeat("body.", n) + "b.body." + strings.Repeat("body.", n) + "c.body"
		start := time.Now()
		if MaybeSamePlace(sub, full) {
			t.Fatalf("S2 contiguous: expected false")
		}
		if d := time.Since(start); d > maxDur {
			t.Fatalf("S2 contiguous O(N^2): took %v (limit %v)", d, maxDur)
		}

		// Path 2 (Boundary 1: i==m.maxCut across j in [0..p.maxCut]):
		// m starts with list token so maxCut=0, mTail = [body... a body]; p has p.maxCut = 2*n.
		pEnv := strings.Repeat("body.", 2*n) + "b.body"
		start = time.Now()
		if MaybeSamePlace(sub, pEnv) {
			t.Fatalf("S2 boundary1: expected false")
		}
		if d := time.Since(start); d > maxDur {
			t.Fatalf("S2 boundary1 O(N^2): took %v (limit %v)", d, maxDur)
		}

		// Path 3 (Boundary 2: j==p.maxCut across i in [startI..m.maxCut]):
		// m has m.maxCut = 2*n leading env words + a.body; p starts with list token so p.maxCut=0.
		mEnv := strings.Repeat("body.", 2*n) + "a.body"
		pTail := "[0]." + strings.Repeat("body.", n) + "b.body"
		start = time.Now()
		if MaybeSamePlace(mEnv, pTail) {
			t.Fatalf("S2 boundary2: expected false")
		}
		if d := time.Since(start); d > maxDur {
			t.Fatalf("S2 boundary2 O(N^2): took %v (limit %v)", d, maxDur)
		}
	})
}

func TestMaybeSamePlace_L1_DeepPartialGlob_And_T1_KMPFallback(t *testing.T) {
	t.Run("L1_PartialGlobOver256PiecesReturnsTrueLinear", func(t *testing.T) {
		// > 256 pieces with '*' inside a word -> "may be the same place" (true).
		m258 := "1." + strings.Repeat("body.", 255) + "a.body*"
		if !MaybeSamePlace(m258, "header.email") {
			t.Fatalf("L1: mark with >256 pieces and partial '*' word must return true")
		}
		if MaybeSamePlace(m258, "") {
			t.Fatalf("L1: empty place must still return false")
		}

		// Boundary: exactly 256 pieces with '*' inside a word still evaluates normally.
		m256 := strings.Repeat("body.", 254) + "a.body*"
		if MaybeSamePlace(m256, "header.email") {
			t.Fatalf("L1 boundary: 256 pieces (not >256) with mismatching header.email must return false")
		}

		// Exact-word mark (>256 pieces, NO '*' inside a word) stays exact via KMP.
		mExact := strings.Repeat("body.", 300) + "a"
		pExact := strings.Repeat("body.", 300) + "b"
		if MaybeSamePlace(mExact, pExact) {
			t.Fatalf("L1 non-regression: >256 exact-word mark without '*' must stay false")
		}

		// adversarial input: 10k pieces with trailing "body*" vs 20k place -> O(N) & true.
		m10k := "1." + strings.Repeat("body.", 10000) + "a.body*"
		p20k := strings.Repeat("body.", 20000) + "1.b.body"
		start := time.Now()
		got := MaybeSamePlace(m10k, p20k)
		elapsed := time.Since(start)
		if !got {
			t.Fatalf("L1 10k: expected true for >256 pieces with partial '*' word")
		}
		if elapsed > 80*time.Millisecond {
			t.Fatalf("L1 10k: took %v > 80ms", elapsed)
		}
	})

	t.Run("T1_KMPPositiveBorders_And_NaiveOracleParity", func(t *testing.T) {
		// Positive rows that specifically require non-zero KMP LPS fallback borders.
		if !MaybeSamePlace("body.body.a", "x.body.body.body.a") {
			t.Fatalf("T1: wordsContiguousMatch KMP border case must return true")
		}
		if !MaybeSamePlace("body.body.body.a", "[0].body.body.a.z") {
			t.Fatalf("T1: suffixPrefixMatchInRange KMP border case must return true")
		}

		// Independent naive oracle (no KMP, no shared wordsContiguousMatch).
		naivePrefix := func(pref, full []string) bool {
			if len(pref) > len(full) {
				return false
			}
			for i := range pref {
				if !wordMatch(pref[i], full[i]) {
					return false
				}
			}
			return true
		}
		naiveContig := func(sub, full []string) bool {
			if len(sub) > len(full) {
				return false
			}
			for s := 0; s <= len(full)-len(sub); s++ {
				if naivePrefix(sub, full[s:]) {
					return true
				}
			}
			return false
		}
		naiveSeq := func(m, p maybeSeq) bool {
			if !numsCompatible(m.nums, p.nums) {
				return false
			}
			for i := 0; i <= m.maxCut; i++ {
				mHadEnv := m.baseHadEnv || i > 0
				mw := m.words[i:]
				for j := 0; j <= p.maxCut; j++ {
					pw := p.words[j:]
					if len(mw) == 0 && len(pw) == 0 {
						return true
					}
					if len(mw) == 0 {
						if len(m.nums) == 0 || p.hasList || len(p.nums) > 0 {
							return true
						}
						continue
					}
					if len(pw) == 0 {
						continue
					}
					if naivePrefix(mw, pw) || (!mHadEnv && naiveContig(mw, pw)) {
						return true
					}
				}
			}
			return false
		}

		vocab := []string{"body", "request", "query", "form", "data", "a", "b", "x*", "[0]", "[1]", "[]", "*"}
		var seed uint64 = 0x517cc1b727220a95
		next := func(n int) int {
			seed = seed*6364136223846793005 + 1442695040888963407
			return int((seed >> 33) % uint64(n))
		}
		makePath := func(allowGlob bool) string {
			k := 1 + next(6)
			parts := make([]string, 0, k)
			for i := 0; i < k; i++ {
				lim := len(vocab)
				w := vocab[next(lim)]
				if !allowGlob && w == "x*" {
					w = "a"
				}
				parts = append(parts, w)
			}
			return strings.Join(parts, ".")
		}
		for r := 0; r < 600; r++ {
			ms := makePath(true)
			ps := makePath(false)
			got := MaybeSamePlace(ms, ps)
			mp := parseMaybePlace(ms)
			pp := parseMaybePlace(ps)
			want := false
			if mp.raw != "" && pp.raw != "" {
				if mp.raw == "*" || pp.raw == "*" {
					want = true
				} else {
					for _, a := range mp.seqs {
						for _, b := range pp.seqs {
							if naiveSeq(a, b) {
								want = true
							}
						}
					}
				}
			}
			if got != want {
				t.Fatalf("T1 parity round %d mark=%q place=%q: got %v want %v", r, ms, ps, got, want)
			}
		}
	})
}
