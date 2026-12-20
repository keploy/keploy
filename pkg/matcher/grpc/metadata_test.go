package grpc

import (
	"encoding/base64"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// metaCase is a recorded unary answer whose headers and trailers carry the
// given custom metadata, beside the ones every gRPC answer has.
func metaCase(headers, trailers map[string]string, noise map[string][]string) *models.TestCase {
	tc := grpcTestCase(`1: {"o-1"}`, noise)
	for k, v := range headers {
		tc.GrpcResp.Headers.OrdinaryHeaders[k] = v
	}
	for k, v := range trailers {
		tc.GrpcResp.Trailers.OrdinaryHeaders[k] = v
	}
	return tc
}

func metaActual(headers, trailers map[string]string) *models.GrpcResp {
	a := grpcActual(`1: {"o-1"}`)
	for k, v := range headers {
		a.Headers.OrdinaryHeaders[k] = v
	}
	for k, v := range trailers {
		a.Trailers.OrdinaryHeaders[k] = v
	}
	return a
}

func rowOf(rows []models.HeaderResult, key string) (models.HeaderResult, bool) {
	for _, r := range rows {
		if r.Expected.Key == key || r.Actual.Key == key {
			return r, true
		}
	}
	return models.HeaderResult{}, false
}

func TestMatch_CustomMetadataIsCompared(t *testing.T) {
	noNoise := map[string]map[string][]string{}

	t.Run("a custom header whose value changed fails as a changed header", func(t *testing.T) {
		tc := metaCase(map[string]string{"x-tenant": "acme"}, nil, nil)
		pass, res := Match(tc, metaActual(map[string]string{"x-tenant": "other"}, nil), noNoise, false, zap.NewNop(), false)
		if pass {
			t.Fatal("a changed custom header passed")
		}
		if !hasCategory(res, models.HeaderChanged) || res.FailureInfo.Risk != models.Medium {
			t.Fatalf("graded %v %v, want HeaderChanged at Medium", res.FailureInfo.Category, res.FailureInfo.Risk)
		}
		row, ok := rowOf(res.HeadersResult, "x-tenant")
		if !ok || row.Normal || row.Expected.Value[0] != "acme" || row.Actual.Value[0] != "other" {
			t.Fatalf("x-tenant row = %+v, %v", row, ok)
		}
	})

	t.Run("the same custom header and trailer pass", func(t *testing.T) {
		tc := metaCase(map[string]string{"x-tenant": "acme"}, map[string]string{"x-checksum": "abc"}, nil)
		pass, res := Match(tc, metaActual(map[string]string{"x-tenant": "acme"}, map[string]string{"x-checksum": "abc"}), noNoise, false, zap.NewNop(), false)
		if !pass {
			t.Fatalf("identical metadata failed: %+v %+v", res.HeadersResult, res.TrailerResult)
		}
		if row, ok := rowOf(res.TrailerResult, "x-checksum"); !ok || !row.Normal {
			t.Fatalf("x-checksum trailer row = %+v, %v", row, ok)
		}
	})

	t.Run("a custom trailer the answer dropped fails", func(t *testing.T) {
		tc := metaCase(nil, map[string]string{"x-checksum": "abc"}, nil)
		pass, res := Match(tc, metaActual(nil, nil), noNoise, false, zap.NewNop(), false)
		if pass {
			t.Fatal("a dropped trailer passed")
		}
		row, ok := rowOf(res.TrailerResult, "x-checksum")
		if !ok || row.Normal || row.Actual.Value != nil {
			t.Fatalf("x-checksum row = %+v, %v; want the absent side nil", row, ok)
		}
	})

	t.Run("a header the answer added fails", func(t *testing.T) {
		pass, _ := Match(metaCase(nil, nil, nil), metaActual(map[string]string{"x-debug": "1"}, nil), noNoise, false, zap.NewNop(), false)
		if pass {
			t.Fatal("an added header passed")
		}
	})

	t.Run("headers that are the gRPC library's, not the service's, are left out", func(t *testing.T) {
		tc := metaCase(map[string]string{"grpc-accept-encoding": "gzip", "grpc-encoding": "gzip"}, nil, nil)
		pass, res := Match(tc, metaActual(map[string]string{"grpc-accept-encoding": "identity,deflate,gzip"}, nil), noNoise, false, zap.NewNop(), false)
		if !pass {
			t.Fatalf("transport headers failed the test: %+v", res.HeadersResult)
		}
	})
}

func TestMatch_StatusMessageIsCompared(t *testing.T) {
	noNoise := map[string]map[string][]string{}
	failed := func(msg string) *models.TestCase {
		tc := metaCase(nil, map[string]string{"grpc-message": msg}, nil)
		tc.GrpcResp.Trailers.OrdinaryHeaders["grpc-status"] = "9"
		return tc
	}
	failedActual := func(msg string) *models.GrpcResp {
		return metaActual(nil, map[string]string{"grpc-status": "9", "grpc-message": msg})
	}

	t.Run("a changed grpc-message fails", func(t *testing.T) {
		pass, res := Match(failed("order already shipped"), failedActual("order not found"), noNoise, false, zap.NewNop(), false)
		if pass {
			t.Fatal("a changed status message passed")
		}
		if row, ok := rowOf(res.TrailerResult, "grpc-message"); !ok || row.Normal {
			t.Fatalf("grpc-message row = %+v, %v", row, ok)
		}
		if !hasCategory(res, models.HeaderChanged) {
			t.Fatalf("categories %v, want HeaderChanged", res.FailureInfo.Category)
		}
	})

	t.Run("the recording's percent-encoding is the message the client decoded", func(t *testing.T) {
		pass, res := Match(failed("caf%C3%A9 closed 100%25"), failedActual("café closed 100%"), noNoise, false, zap.NewNop(), false)
		if !pass {
			t.Fatalf("the same message, encoded on the wire, failed: %+v", res.TrailerResult)
		}
	})

	t.Run("no message and an empty one are the same answer", func(t *testing.T) {
		tc := metaCase(nil, nil, nil) // recorded with no grpc-message at all
		pass, res := Match(tc, metaActual(nil, map[string]string{"grpc-message": ""}), noNoise, false, zap.NewNop(), false)
		if !pass {
			t.Fatalf("an empty grpc-message failed against none: %+v", res.TrailerResult)
		}
	})
}

func TestMatch_VolatileMetadata(t *testing.T) {
	noNoise := map[string]map[string][]string{}
	tc := func() *models.TestCase { return metaCase(map[string]string{"x-request-id": "r-1"}, nil, nil) }

	t.Run("a per-call id that changed passes with auto header noise", func(t *testing.T) {
		pass, res := Match(tc(), metaActual(map[string]string{"x-request-id": "r-2"}, nil), noNoise, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
		if !pass {
			t.Fatalf("x-request-id drift failed: %+v", res.HeadersResult)
		}
		if row, _ := rowOf(res.HeadersResult, "x-request-id"); !row.Normal {
			t.Fatalf("x-request-id row not forgiven: %+v", row)
		}
	})

	t.Run("without auto header noise it is compared", func(t *testing.T) {
		if pass, _ := Match(tc(), metaActual(map[string]string{"x-request-id": "r-2"}, nil), noNoise, false, zap.NewNop(), false); pass {
			t.Fatal("x-request-id drift passed with auto header noise off")
		}
	})

	t.Run("a per-call id the answer dropped still fails", func(t *testing.T) {
		if pass, _ := Match(tc(), metaActual(nil, nil), noNoise, false, zap.NewNop(), false, WithAutoHeaderNoise(true)); pass {
			t.Fatal("a dropped x-request-id passed")
		}
	})

	t.Run("a header that is not volatile is not forgiven", func(t *testing.T) {
		c := metaCase(map[string]string{"x-tenant": "acme"}, nil, nil)
		if pass, _ := Match(c, metaActual(map[string]string{"x-tenant": "other"}, nil), noNoise, false, zap.NewNop(), false, WithAutoHeaderNoise(true)); pass {
			t.Fatal("x-tenant drift was forgiven as volatile")
		}
	})
}

func TestMatch_MetadataNoise(t *testing.T) {
	noNoise := map[string]map[string][]string{}

	t.Run("a header noise entry excuses a trailer of that name", func(t *testing.T) {
		tc := metaCase(nil, map[string]string{"x-checksum": "abc"}, map[string][]string{"header": {"x-checksum"}})
		pass, res := Match(tc, metaActual(nil, map[string]string{"x-checksum": "def"}), noNoise, false, zap.NewNop(), false)
		if !pass {
			t.Fatalf("noise did not excuse the trailer: %+v", res.TrailerResult)
		}
		if row, _ := rowOf(res.TrailerResult, "x-checksum"); !row.Normal {
			t.Fatalf("excused trailer row reads as a difference: %+v", row)
		}
	})

	t.Run("the whole-header entry excuses every custom header", func(t *testing.T) {
		tc := metaCase(map[string]string{"x-tenant": "acme"}, nil, map[string][]string{"header": {}})
		if pass, res := Match(tc, metaActual(map[string]string{"x-tenant": "other"}, nil), noNoise, false, zap.NewNop(), false); !pass {
			t.Fatalf("header: [] did not excuse x-tenant: %+v", res.HeadersResult)
		}
	})

	t.Run("no noise entry excuses grpc-status", func(t *testing.T) {
		tc := metaCase(nil, nil, map[string][]string{"header": {"grpc-status"}})
		if pass, _ := Match(tc, metaActual(nil, map[string]string{"grpc-status": "13"}), noNoise, false, zap.NewNop(), false); pass {
			t.Fatal("a grpc-status change passed under a header noise entry")
		}
	})
}

func TestMatch_TrailersOnlyMetadata(t *testing.T) {
	// A Trailers-Only recording: one header block that ended the call, its
	// custom metadata in it. grpc-go hands that block to the client as the
	// trailers, so the replayed answer carries it there.
	tc := grpcTestCase(``, nil)
	tc.GrpcResp.Headers.OrdinaryHeaders = map[string]string{"content-type": "application/grpc", "grpc-status": "5", "grpc-message": "no such order", "x-tenant": "acme"}
	tc.GrpcResp.Trailers = models.GrpcHeaders{}
	actual := grpcActual(``)
	actual.Trailers.OrdinaryHeaders = map[string]string{"grpc-status": "5", "grpc-message": "no such order", "x-tenant": "acme"}

	pass, res := Match(tc, actual, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if !pass {
		t.Fatalf("a Trailers-Only answer with its metadata in the trailers failed: headers %+v trailers %+v", res.HeadersResult, res.TrailerResult)
	}
	if _, ok := rowOf(res.HeadersResult, "x-tenant"); ok {
		t.Fatal("the Trailers-Only block was compared as headers too")
	}

	actual.Trailers.OrdinaryHeaders["x-tenant"] = "other"
	if pass, _ := Match(tc, actual, map[string]map[string][]string{}, false, zap.NewNop(), false); pass {
		t.Fatal("a changed Trailers-Only metadata value passed")
	}
}

func TestMatch_BinaryMetadata(t *testing.T) {
	raw := []byte{0x00, 0xff, 0x10, 'k'}
	// keploy's replay client holds a -bin value as unpadded base64
	// (pkg.metadataValue); the recording holds the wire's, here padded.
	tc := metaCase(nil, map[string]string{"x-sig-bin": base64.StdEncoding.EncodeToString(raw)}, nil)
	pass, res := Match(tc, metaActual(nil, map[string]string{"x-sig-bin": base64.RawStdEncoding.EncodeToString(raw)}), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if !pass {
		t.Fatalf("the same binary trailer, base64 on the wire, failed: %+v", res.TrailerResult)
	}
	if pass, _ := Match(tc, metaActual(nil, map[string]string{"x-sig-bin": base64.RawStdEncoding.EncodeToString([]byte("other"))}), map[string]map[string][]string{}, false, zap.NewNop(), false); pass {
		t.Fatal("a different binary trailer passed")
	}
	// A status's details whose message holds ", " (google.rpc.Status bytes),
	// two values of one name: each value stays whole.
	details := []byte{0x08, 0x03, 0x12, 0x08, 'b', 'a', 'd', ' ', 'a', ',', ' ', 'b'}
	two := base64.StdEncoding.EncodeToString(details) + ", " + base64.StdEncoding.EncodeToString([]byte{1})
	tc = metaCase(nil, map[string]string{"grpc-status-details-bin": two}, nil)
	live := base64.RawStdEncoding.EncodeToString(details) + ", " + base64.RawStdEncoding.EncodeToString([]byte{1})
	if pass, res := Match(tc, metaActual(nil, map[string]string{"grpc-status-details-bin": live}), map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
		t.Fatalf("status details holding \", \" failed against themselves: %+v", res.TrailerResult)
	}
}

func TestMatch_RepeatedMetadataNames(t *testing.T) {
	noNoise := map[string]map[string][]string{}
	run := func(recorded, live string) bool {
		pass, _ := Match(metaCase(map[string]string{"x-shard": recorded}, nil, nil), metaActual(map[string]string{"x-shard": live}, nil), noNoise, false, zap.NewNop(), false)
		return pass
	}
	if !run("a, b", "a, b") {
		t.Fatal("every value of a name sent twice, recorded and replayed alike, failed")
	}
	if !run("b", "a, b") {
		t.Fatal("a recording keploy made keeping the last value alone failed against its own answer")
	}
	if run("a, b", "b") {
		t.Fatal("an answer that dropped a value of a name the recording holds two of passed")
	}
	if run("c", "a, b") {
		t.Fatal("an answer whose last value is not the recorded one passed")
	}
}

func TestMatch_AnOKCallsStatusMessageIsNotCompared(t *testing.T) {
	// grpc-go hands its caller no message for an OK call, so keploy's replay
	// holds "" whatever the server sent with OK.
	tc := metaCase(nil, map[string]string{"grpc-message": "OK"}, nil)
	pass, res := Match(tc, metaActual(nil, map[string]string{"grpc-message": ""}), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if !pass {
		t.Fatalf("an OK call's message, which replay never sees, failed the test: %+v", res.TrailerResult)
	}
}

func TestMatch_ARecordingThatLostItsTrailersComparesOnlyTheStatus(t *testing.T) {
	tc := grpcTestCase(`1: {"o-1"}`, nil)
	tc.GrpcResp.Trailers = models.GrpcHeaders{} // no grpc-status anywhere
	actual := metaActual(nil, map[string]string{"x-checksum": "abc", "grpc-message": ""})
	pass, res := Match(tc, actual, map[string]map[string][]string{}, false, zap.NewNop(), false)
	if pass || res.StatusCode.Normal {
		t.Fatalf("a recording with no grpc-status must fail on status: pass=%v status=%+v", pass, res.StatusCode)
	}
	for _, tr := range res.TrailerResult {
		if !tr.Normal {
			t.Fatalf("a recording with no trailers failed on the answer's trailers: %+v", res.TrailerResult)
		}
	}
}

func TestAsClientReads(t *testing.T) {
	raw := string([]byte{0x00, 0xff})
	got := AsClientReads(models.GrpcHeaders{OrdinaryHeaders: map[string]string{
		"grpc-status":  "5",
		"grpc-message": "caf%C3%A9 100%25",
		"x-sig-bin":    base64.StdEncoding.EncodeToString([]byte(raw)),
		"x-tenant":     "a%41",
	}})
	want := map[string]string{"grpc-status": "5", "grpc-message": "café 100%", "x-sig-bin": base64.RawStdEncoding.EncodeToString([]byte(raw)), "x-tenant": "a%41"}
	for k, v := range want {
		if got.OrdinaryHeaders[k] != v {
			t.Fatalf("%s = %q, want %q", k, got.OrdinaryHeaders[k], v)
		}
	}
	// The recording stood in for an answer the app never finished reads as
	// itself: nothing differs.
	tc := metaCase(nil, map[string]string{"grpc-status": "5", "grpc-message": "caf%C3%A9", "x-sig-bin": base64.RawStdEncoding.EncodeToString([]byte(raw))}, nil)
	actual := grpcActual(`1: {"o-1"}`)
	actual.Trailers = AsClientReads(tc.GrpcResp.TrailersAsRead())
	if pass, res := Match(tc, actual, map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
		t.Fatalf("a recording's trailers, stood in as a client reads them, differed from themselves: %+v", res.TrailerResult)
	}
}

func TestMatch_APatternKeptTrailerIsAChangedHeader(t *testing.T) {
	tc := metaCase(nil, map[string]string{"x-checksum": "abc"}, nil)
	global := map[string]map[string][]string{"header": {"x-checksum": {"^z"}}}
	pass, res := Match(tc, metaActual(nil, map[string]string{"x-checksum": "def"}), global, false, zap.NewNop(), false)
	if pass {
		t.Fatal("a trailer outside its noise pattern passed")
	}
	if !hasCategory(res, models.HeaderChanged) || hasCategory(res, models.SchemaUnchanged) {
		t.Fatalf("a pattern-kept trailer graded %v, want HeaderChanged alone", res.FailureInfo.Category)
	}
}

func TestMatch_BinaryMetadataIsShownInOneForm(t *testing.T) {
	tc := metaCase(nil, map[string]string{"x-sig-bin": base64.StdEncoding.EncodeToString([]byte{1, 2, 3})}, nil)
	_, res := Match(tc, metaActual(nil, map[string]string{"x-sig-bin": base64.RawStdEncoding.EncodeToString([]byte{9})}), map[string]map[string][]string{}, false, zap.NewNop(), false)
	row, ok := rowOf(res.TrailerResult, "x-sig-bin")
	if !ok || row.Normal {
		t.Fatalf("row = %+v, %v", row, ok)
	}
	if row.Expected.Value[0] != base64.RawStdEncoding.EncodeToString([]byte{1, 2, 3}) || row.Actual.Value[0] != base64.RawStdEncoding.EncodeToString([]byte{9}) {
		t.Fatalf("a binary trailer shown as %q against %q, want both unpadded base64", row.Expected.Value[0], row.Actual.Value[0])
	}
}

func TestMatch_MetadataNoiseNamesHeadersAsHTTPNoiseDoes(t *testing.T) {
	// One global header entry, "trace", names x-trace-id on an HTTP answer
	// (matcher.SubstringKeyMatch) and on a gRPC one alike.
	tc := metaCase(map[string]string{"x-trace-id": "t-1"}, nil, nil)
	global := map[string]map[string][]string{"header": {"trace": {}}}
	if pass, res := Match(tc, metaActual(map[string]string{"x-trace-id": "t-2"}, nil), global, false, zap.NewNop(), false); !pass {
		t.Fatalf("a header entry that names x-trace-id on an HTTP answer did not on a gRPC one: %+v", res.HeadersResult)
	}
}

func TestMatch_BinaryMetadata_CCoreTrueBinary(t *testing.T) {
	noNoise := map[string]map[string][]string{}
	rawA := []byte{0x01, 0x02, 0xab, 0xcd}
	rawB := []byte{0xff, 0x00}
	rawComma := []byte{0x08, 0x03, 0x12, 0x08, 'b', 'a', 'd', ' ', 'a', ',', ' ', 'b'}
	rawASCII := []byte("abcd")

	// Legacy local YAML recording containing C-core NUL-prefixed true-binary
	// metadata matches replay's unpadded base64 across single, ASCII, embedded
	// comma, repeated, and empty values.
	tc := metaCase(
		map[string]string{
			"x-init-bin":  "\x00" + string(rawA),
			"x-ascii-bin": "\x00" + string(rawASCII),
			"x-empty-bin": "\x00",
		},
		map[string]string{
			"x-tail-bin":              "\x00" + string(rawA) + ", \x00" + string(rawB),
			"grpc-status-details-bin": "\x00" + string(rawComma),
		},
		nil,
	)
	actual := metaActual(
		map[string]string{
			"x-init-bin":  base64.RawStdEncoding.EncodeToString(rawA),
			"x-ascii-bin": base64.RawStdEncoding.EncodeToString(rawASCII),
			"x-empty-bin": "",
		},
		map[string]string{
			"x-tail-bin":              base64.RawStdEncoding.EncodeToString(rawA) + ", " + base64.RawStdEncoding.EncodeToString(rawB),
			"grpc-status-details-bin": base64.RawStdEncoding.EncodeToString(rawComma),
		},
	)
	if pass, res := Match(tc, actual, noNoise, false, zap.NewNop(), false); !pass {
		t.Fatalf("C-core true-binary recording failed to match base64 replay: headers=%+v trailers=%+v", res.HeadersResult, res.TrailerResult)
	}

	// Changing the live bytes must still fail.
	wrong := metaActual(
		map[string]string{
			"x-init-bin":  base64.RawStdEncoding.EncodeToString([]byte{0x99}),
			"x-ascii-bin": base64.RawStdEncoding.EncodeToString(rawASCII),
			"x-empty-bin": "",
		},
		actual.Trailers.OrdinaryHeaders,
	)
	if pass, _ := Match(tc, wrong, noNoise, false, zap.NewNop(), false); pass {
		t.Fatal("different live binary header matched C-core true-binary recording")
	}

	// AsClientReads normalizes NUL-prefixed true-binary trailers to unpadded base64.
	got := AsClientReads(models.GrpcHeaders{OrdinaryHeaders: map[string]string{
		"x-tail-bin":              "\x00" + string(rawA) + ", \x00" + string(rawB),
		"grpc-status-details-bin": "\x00" + string(rawComma),
	}})
	wantTail := base64.RawStdEncoding.EncodeToString(rawA) + ", " + base64.RawStdEncoding.EncodeToString(rawB)
	if got.OrdinaryHeaders["x-tail-bin"] != wantTail {
		t.Fatalf("AsClientReads x-tail-bin = %q, want %q", got.OrdinaryHeaders["x-tail-bin"], wantTail)
	}
	if got.OrdinaryHeaders["grpc-status-details-bin"] != base64.RawStdEncoding.EncodeToString(rawComma) {
		t.Fatalf("AsClientReads grpc-status-details-bin = %q, want %q", got.OrdinaryHeaders["grpc-status-details-bin"], base64.RawStdEncoding.EncodeToString(rawComma))
	}
}
