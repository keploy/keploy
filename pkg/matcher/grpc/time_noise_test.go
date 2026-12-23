package grpc

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
)

func respWith(body string, headers, trailers map[string]string) models.GrpcResp {
	r := models.GrpcResp{
		Headers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"content-type": "application/grpc"}},
		Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
	}
	for k, v := range headers {
		r.Headers.OrdinaryHeaders[k] = v
	}
	for k, v := range trailers {
		r.Trailers.OrdinaryHeaders[k] = v
	}
	r.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: body}})
	return r
}

func TestTimeShapedNoise(t *testing.T) {
	now := time.Now()
	rfc := now.UTC().Format(time.RFC3339)
	nanos := fmt.Sprint(now.UnixNano())
	secs := now.Unix()

	t.Run("time-shaped body fields, a Timestamp message, and a dated trailer", func(t *testing.T) {
		body := fmt.Sprintf("1: {\"o-1\"}\n2: {%q}\n3: %s\n4: {\n  1: %d\n  2: 120\n}\n5: {\n  6: {%q}\n}\n7: 42", rfc, nanos, secs, rfc)
		got := TimeShapedNoise(respWith(body, map[string]string{"x-tenant": "acme"}, map[string]string{"x-served-at": rfc}))
		want := []string{"body.2", "body.3", "body.4", "body.5.6", "header.=x-served-at"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("TimeShapedNoise = %v, want %v", got, want)
		}
	})

	t.Run("nothing time-shaped: no noise", func(t *testing.T) {
		if got := TimeShapedNoise(respWith("1: {\"o-1\"}\n2: 42\n3: {\n  1: 7\n}", nil, nil)); len(got) != 0 {
			t.Fatalf("TimeShapedNoise = %v, want none", got)
		}
	})

	t.Run("a message with seconds and more than nanos beside them is not a Timestamp", func(t *testing.T) {
		body := fmt.Sprintf("4: {\n  1: %d\n  2: 5\n  3: 9\n}", secs)
		if got := TimeShapedNoise(respWith(body, nil, nil)); len(got) != 0 {
			t.Fatalf("TimeShapedNoise = %v, want none", got)
		}
	})

	t.Run("a Timestamp of long ago is not now", func(t *testing.T) {
		body := "4: {\n  1: 946684800\n  2: 0\n}"
		if got := TimeShapedNoise(respWith(body, nil, nil)); len(got) != 0 {
			t.Fatalf("TimeShapedNoise = %v, want none", got)
		}
	})

	t.Run("every message of a stream is read", func(t *testing.T) {
		r := respWith("1: 1", nil, nil)
		r.SetMessages([]models.GrpcLengthPrefixedMessage{{DecodedData: "1: 1"}, {DecodedData: fmt.Sprintf("2: {%q}", rfc)}})
		if got := TimeShapedNoise(r); !reflect.DeepEqual(got, []string{"body.2"}) {
			t.Fatalf("TimeShapedNoise = %v, want [body.2]", got)
		}
	})

	t.Run("a body kept as JSON is named by its JSON path", func(t *testing.T) {
		got := TimeShapedNoise(respWith(fmt.Sprintf(`{"order":{"id":"o-1","updatedAt":%q}}`, rfc), nil, nil))
		if !reflect.DeepEqual(got, []string{"body.order.updatedAt"}) {
			t.Fatalf("TimeShapedNoise = %v, want [body.order.updatedAt]", got)
		}
	})

	t.Run("the status trailers and transport headers are not noise", func(t *testing.T) {
		if got := TimeShapedNoise(respWith("1: 1", map[string]string{"grpc-accept-encoding": rfc}, map[string]string{"grpc-message": rfc})); len(got) != 0 {
			t.Fatalf("TimeShapedNoise = %v, want none", got)
		}
	})

	// The noise written is the noise the matcher reads: a later answer whose
	// time fields moved passes against it.
	t.Run("the written keys excuse the drift they name", func(t *testing.T) {
		body := func(ts time.Time) string {
			return fmt.Sprintf("1: {\"o-1\"}\n2: {%q}\n4: {\n  1: %d\n  2: %d\n}", ts.UTC().Format(time.RFC3339), ts.Unix(), ts.Nanosecond())
		}
		rec := respWith(body(now), nil, nil)
		noise := map[string][]string{}
		for _, k := range TimeShapedNoise(rec) {
			noise[k] = []string{}
		}
		tc := &models.TestCase{Name: "t", GrpcResp: rec, Noise: noise}
		later := respWith(body(now.Add(90*time.Second)), nil, nil)
		if pass, res := Match(tc, &later, map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
			t.Fatalf("drift in the noised time fields failed: noise %v, %+v", noise, res.BodyResult)
		}
		tc.Noise = nil
		if pass, _ := Match(tc, &later, map[string]map[string][]string{}, false, zap.NewNop(), false); !pass {
			t.Fatal("Case 37n: unlearned time-to-time drift must pass as today")
		}
		nonTime := respWith("1: {\"o-1\"}\n2: {\"not-a-time\"}\n4: {\n  1: 1\n  2: 2\n}", nil, nil)
		if pass, _ := Match(tc, &nonTime, map[string]map[string][]string{}, false, zap.NewNop(), false); pass {
			t.Fatal("time replaced by non-time without noise must fail strictly")
		}
	})
}

// A time string protoscope reads as a message (epoch nanoseconds whose
// digits happen to parse as fields: '1' a fixed64 field 6 of the next eight
// digits, '5' a fixed32 field 6 of the next four, twice) is a time by its
// text, as it is when protoscope writes it as a string.
func TestTimeShapedNoiseReadsATimeProtoscopeReadAsAMessage(t *testing.T) {
	digits := []byte(fmt.Sprint(time.Now().UnixNano()))
	if len(digits) != 19 || digits[0] != '1' {
		t.Fatalf("now in nanoseconds is %s: the shape below is built for 19 digits starting with 1", digits)
	}
	digits[9], digits[14] = '5', '5'
	stamp := string(digits)
	if !pkg.IsTime(stamp) {
		t.Fatalf("%s is no time", stamp)
	}
	var body []byte
	body = protowire.AppendTag(body, 1, protowire.BytesType)
	body = protowire.AppendString(body, "o-1")
	body = protowire.AppendTag(body, 3, protowire.BytesType)
	body = protowire.AppendString(body, stamp)
	text := protoscope.Write(body, protoscope.WriterOptions{})
	if strings.Contains(text, stamp) {
		t.Fatalf("protoscope wrote the time as a string, not the case under test:\n%s", text)
	}
	if got := TimeShapedNoise(respWith(text, nil, nil)); !reflect.DeepEqual(got, []string{"body.3"}) {
		t.Fatalf("noise %v for\n%s\nwant body.3", got, text)
	}
	// A message holding a date string of 10 bytes reads as text too (its
	// tag and length bytes are newlines, "\n\n2024-12-15"), but it is the
	// message, not a time: its field is.
	date := time.Now().Format(time.DateOnly)
	var inner, wrapped []byte
	inner = protowire.AppendTag(inner, 1, protowire.BytesType)
	inner = protowire.AppendString(inner, date)
	wrapped = protowire.AppendTag(wrapped, 3, protowire.BytesType)
	wrapped = protowire.AppendBytes(wrapped, inner)
	text = protoscope.Write(wrapped, protoscope.WriterOptions{})
	if got := TimeShapedNoise(respWith(text, nil, nil)); !reflect.DeepEqual(got, []string{"body.3.1"}) {
		t.Fatalf("noise %v for\n%s\nwant body.3.1", got, text)
	}
}

// Case 37n: an old gRPC recording with NO noise entries ignores differing
// response timestamps (protobuf Timestamp / RFC3339 / trailer) when both sides
// carry times, refuses time-to-non-time, business-field drift, lookalike
// header swallowing, cross-block header-to-trailer moves, partial stream or
// repeated-field corruption, and respects learned regex entries.
func TestCase37n_UnlearnedGrpcResponseTimeNoise(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-30 * 24 * time.Hour)
	mkResp := func(ts time.Time, label string) models.GrpcResp {
		r := models.GrpcResp{
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{"content-type": "application/grpc", "date": ts.Format(time.RFC1123), "x-candidate-id": "cand-1"}},
			Trailers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0", "x-served-at": ts.Format(time.RFC3339)}},
			Timestamp: ts,
		}
		r.SetMessages([]models.GrpcLengthPrefixedMessage{{
			DecodedData: fmt.Sprintf("1: {%q}\n2: {\n  1: %d\n  2: 123\n}", label, ts.Unix()),
		}})
		return r
	}
	tc := &models.TestCase{
		Name:     "grpc-order-1",
		Kind:     models.GRPC_EXPORT,
		Created:  old.Unix(),
		GrpcResp: mkResp(old, "ok"),
	}
	actMoved := mkResp(now, "ok")
	if pass, _ := Match(tc, &actMoved, nil, false, zap.NewNop(), false); !pass {
		t.Fatal("Case 37n: old gRPC recording with unlearned Timestamp + date header + trailer failed when time moved")
	}
	actBadLabel := mkResp(now, "broken")
	if pass, _ := Match(tc, &actBadLabel, nil, false, zap.NewNop(), false); pass {
		t.Fatal("non-time gRPC field change must still fail strictly")
	}

	t.Run("date header never swallows lookalike x-candidate-id drift or absence", func(t *testing.T) {
		actLookalike := mkResp(now, "ok")
		actLookalike.Headers.OrdinaryHeaders["x-candidate-id"] = "cand-WRONG"
		if pass, _ := Match(tc, &actLookalike, nil, false, zap.NewNop(), false); pass {
			t.Fatal("gRPC date header falsely swallowed drift on x-candidate-id")
		}
		actMissing := mkResp(now, "ok")
		delete(actMissing.Headers.OrdinaryHeaders, "x-candidate-id")
		if pass, _ := Match(tc, &actMissing, nil, false, zap.NewNop(), false); pass {
			t.Fatal("gRPC date header falsely swallowed missing x-candidate-id")
		}
	})

	t.Run("header moved to trailer must fail strictly", func(t *testing.T) {
		rec := mkResp(old, "ok")
		rec.Headers.OrdinaryHeaders["x-moved-at"] = old.Format(time.RFC3339)
		act := mkResp(now, "ok")
		act.Trailers.OrdinaryHeaders["x-moved-at"] = now.Format(time.RFC3339)
		tcMove := &models.TestCase{Name: "move", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcMove, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("x-moved-at moving from header to trailer must not be excused")
		}
	})

	t.Run("learned regex entries on trailer, exact header, protoscope body, decoded_data, and child field are respected", func(t *testing.T) {
		for name, noise := range map[string]map[string][]string{
			"trailer":           {"header.x-served-at": {`^2020-`}},
			"exact header":      {"header.=x-served-at": {`^2020-`}},
			"body.2":            {"body.2": {`^never$`}},
			"body.decoded_data": {"body.decoded_data.2": {`^never$`}},
			"body.2.1 child":    {"body.2.1": {`^9999$`}},
		} {
			t.Run(name, func(t *testing.T) {
				tcLearned := *tc
				tcLearned.Noise = noise
				if pass, _ := Match(&tcLearned, &actMoved, nil, false, zap.NewNop(), false); pass {
					t.Fatalf("learned regex entry (%s) was bypassed", name)
				}
			})
		}
	})

	t.Run("gRPC JSON body preserves camelCase regex and avoids global/substring leakage", func(t *testing.T) {
		rec := respWith(fmt.Sprintf(`{"value":%q,"order":{"value":"ok","updatedAt":%q}}`, old.Format(time.RFC3339), old.Format(time.RFC3339)), nil, nil)
		rec.Headers.PseudoHeaders = map[string]string{":status": "200"}
		rec.Timestamp = old
		act := respWith(fmt.Sprintf(`{"value":%q,"order":{"value":"ok","updatedAt":%q}}`, now.Format(time.RFC3339), now.Format(time.RFC3339)), nil, nil)
		act.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcJSON := &models.TestCase{Name: "grpc-json", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcJSON, &act, nil, false, zap.NewNop(), false); !pass {
			t.Fatal("unlearned gRPC JSON time drift should pass")
		}
		tcLearned := *tcJSON
		tcLearned.Noise = map[string][]string{"body.order.updatedAt": {`^2020-`}}
		if pass, _ := Match(&tcLearned, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("camelCase learned regex on gRPC JSON body was bypassed")
		}
		actLeak := respWith(fmt.Sprintf(`{"value":%q,"order":{"value":"BROKEN","updatedAt":%q}}`, now.Format(time.RFC3339), now.Format(time.RFC3339)), nil, nil)
		actLeak.Headers.PseudoHeaders = map[string]string{":status": "200"}
		if pass, _ := Match(tcJSON, &actLeak, nil, false, zap.NewNop(), false); pass {
			t.Fatal("top-level gRPC JSON time field 'value' leaked globally to order.value")
		}
	})

	t.Run("stream message 0 time drift never excuses message 1 corruption", func(t *testing.T) {
		rec := respWith("1: {\"a\"}", nil, nil)
		rec.Headers.PseudoHeaders = map[string]string{":status": "200"}
		rec.Timestamp = old
		rec.SetMessages([]models.GrpcLengthPrefixedMessage{
			{DecodedData: fmt.Sprintf("1: {\"a\"}\n2: {%q}", old.Format(time.RFC3339))},
			{DecodedData: fmt.Sprintf("1: {\"b\"}\n2: {%q}", old.Add(time.Second).Format(time.RFC3339))},
		})
		act := respWith("1: {\"a\"}", nil, nil)
		act.Headers.PseudoHeaders = map[string]string{":status": "200"}
		act.SetMessages([]models.GrpcLengthPrefixedMessage{
			{DecodedData: fmt.Sprintf("1: {\"a\"}\n2: {%q}", now.Format(time.RFC3339))},
			{DecodedData: "1: {\"b\"}\n2: {\"CORRUPTED\"}"},
		})
		tcStream := &models.TestCase{Name: "stream", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcStream, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("stream message 0 time drift falsely excused stream message 1 non-time corruption")
		}
	})

	t.Run("repeated protoscope field occurrence 0 time drift never excuses occurrence 1 corruption", func(t *testing.T) {
		rec := respWith(fmt.Sprintf("1: {\"a\"}\n2: {%q}\n2: {%q}", old.Format(time.RFC3339), old.Add(time.Second).Format(time.RFC3339)), nil, nil)
		rec.Headers.PseudoHeaders = map[string]string{":status": "200"}
		rec.Timestamp = old
		act := respWith(fmt.Sprintf("1: {\"a\"}\n2: {%q}\n2: {\"CORRUPTED\"}", now.Format(time.RFC3339)), nil, nil)
		act.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcRep := &models.TestCase{Name: "repeated", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcRep, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("repeated protoscope field occurrence 0 time drift falsely excused occurrence 1 corruption")
		}
	})

	t.Run("gRPC JSON respects body.decoded_data regex", func(t *testing.T) {
		rec := respWith(fmt.Sprintf(`{"id":"1","at":%q}`, old.Format(time.RFC3339)), nil, nil)
		rec.Headers.PseudoHeaders = map[string]string{":status": "200"}
		rec.Timestamp = old
		act := respWith(fmt.Sprintf(`{"id":"1","at":%q}`, now.Format(time.RFC3339)), nil, nil)
		act.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcDec := &models.TestCase{
			Name:     "grpc-json-decoded-data",
			Kind:     models.GRPC_EXPORT,
			Created:  old.Unix(),
			GrpcResp: rec,
			Noise:    map[string][]string{"body.decoded_data": {`^never$`}},
		}
		if pass, _ := Match(tcDec, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("body.decoded_data regex was bypassed on gRPC JSON body")
		}
	})

	t.Run("protoscope repeated sub-message presence shift and wire-type retype must fail strictly", func(t *testing.T) {
		recShift := respWith(fmt.Sprintf("1: {\n  1: 1\n  2: {%q}\n}\n1: {\n  1: 2\n}", old.Format(time.RFC3339)), nil, nil)
		recShift.Headers.PseudoHeaders = map[string]string{":status": "200"}
		recShift.Timestamp = old
		actShift := respWith(fmt.Sprintf("1: {\n  1: 1\n}\n1: {\n  1: 2\n  2: {%q}\n}", now.Format(time.RFC3339)), nil, nil)
		actShift.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcShift := &models.TestCase{Name: "proto-shift", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: recShift}
		for _, ignoreOrder := range []bool{false, true} {
			if pass, _ := Match(tcShift, &actShift, nil, ignoreOrder, zap.NewNop(), false); pass {
				t.Fatalf("repeated sub-message presence shift falsely passed (ignoreOrdering=%v)", ignoreOrder)
			}
		}

		recTS := respWith(fmt.Sprintf("1: {\"ok\"}\n2: {\n  1: %d\n  2: 123\n}", old.Unix()), nil, nil)
		recTS.Headers.PseudoHeaders = map[string]string{":status": "200"}
		recTS.Timestamp = old
		actStr := respWith(fmt.Sprintf("1: {\"ok\"}\n2: {%q}", now.Format(time.RFC3339)), nil, nil)
		actStr.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcRetype := &models.TestCase{Name: "proto-retype", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: recTS}
		if pass, _ := Match(tcRetype, &actStr, nil, false, zap.NewNop(), false); pass {
			t.Fatal("protoscope Timestamp message retyped to string must fail strictly")
		}
	})

	t.Run("trailers.grpc-message is never forgiven even if time-shaped", func(t *testing.T) {
		rec := mkResp(old, "ok")
		rec.Trailers.OrdinaryHeaders["grpc-status"] = "13"
		rec.Trailers.OrdinaryHeaders["grpc-message"] = old.Format(time.RFC3339)
		act := mkResp(now, "ok")
		act.Trailers.OrdinaryHeaders["grpc-status"] = "13"
		act.Trailers.OrdinaryHeaders["grpc-message"] = now.Format(time.RFC3339)
		tcMsg := &models.TestCase{Name: "grpc-msg", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcMsg, &act, nil, false, zap.NewNop(), false); pass {
			t.Fatal("trailers.grpc-message must never be forgiven as unlearned time noise")
		}
	})

	t.Run("protoscope repeated sub-message multiplicity shift (2,1)->(1,2) fails under ignoreOrdering=true", func(t *testing.T) {
		recMult := respWith(fmt.Sprintf(
			"1: {\n  1: 1\n  2: {%q}\n  2: {%q}\n}\n1: {\n  1: 2\n  2: {%q}\n}",
			old.Format(time.RFC3339), old.Add(time.Second).Format(time.RFC3339), old.Add(2*time.Second).Format(time.RFC3339),
		), nil, nil)
		recMult.Headers.PseudoHeaders = map[string]string{":status": "200"}
		recMult.Timestamp = old
		actMult := respWith(fmt.Sprintf(
			"1: {\n  1: 1\n  2: {%q}\n}\n1: {\n  1: 2\n  2: {%q}\n  2: {%q}\n}",
			now.Format(time.RFC3339), now.Add(time.Second).Format(time.RFC3339), now.Add(2*time.Second).Format(time.RFC3339),
		), nil, nil)
		actMult.Headers.PseudoHeaders = map[string]string{":status": "200"}
		tcMult := &models.TestCase{Name: "proto-mult", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: recMult}
		if pass, _ := Match(tcMult, &actMult, nil, true, zap.NewNop(), false); pass {
			t.Fatal("protoscope repeated sub-message multiplicity shift (2,1)->(1,2) falsely passed under ignoreOrdering=true")
		}
	})

	t.Run("protected gRPC headers are never forgiven or auto-noised", func(t *testing.T) {
		rec := mkResp(old, "ok")
		rec.Headers.OrdinaryHeaders["x-auth-expires"] = old.Format(time.RFC3339)
		act := mkResp(now, "ok")
		act.Headers.OrdinaryHeaders["x-auth-expires"] = now.Format(time.RFC3339)
		tcProt := &models.TestCase{Name: "grpc-prot", Kind: models.GRPC_EXPORT, Created: old.Unix(), GrpcResp: rec}
		if pass, _ := Match(tcProt, &act, nil, true, zap.NewNop(), false); pass {
			t.Fatal("protected gRPC header x-auth-expires was falsely forgiven as unlearned time noise")
		}
		for _, k := range TimeShapedNoiseAt(rec, old) {
			if strings.Contains(k, "x-auth-expires") {
				t.Fatalf("TimeShapedNoiseAt auto-noised protected header: %v", k)
			}
		}
	})

	t.Run("gRPC JSON stream with time in msg 0 and non-time in msg 1 does not emit body.at", func(t *testing.T) {
		r := respWith(`{"at":"`+now.Format(time.RFC3339)+`"}`, nil, nil)
		r.SetMessages([]models.GrpcLengthPrefixedMessage{
			{DecodedData: fmt.Sprintf(`{"at":%q}`, now.Format(time.RFC3339))},
			{DecodedData: `{"at":"NOT_A_TIME"}`},
		})
		for _, k := range TimeShapedNoiseAt(r, now) {
			if k == "body.at" {
				t.Fatalf("TimeShapedNoiseAt emitted body.at despite non-time in stream message 1")
			}
		}
	})

	t.Run("gRPC JSON stream cross-message ID-keyed non-time sibling blocks collapsed {id} key", func(t *testing.T) {
		r := respWith("", nil, nil)
		r.SetMessages([]models.GrpcLengthPrefixedMessage{
			{DecodedData: fmt.Sprintf(`{"items":{"a1b2c3d4e5f6":{"at":%q},"f6e5d4c3b2a1":{"at":%q}}}`, now.Format(time.RFC3339), now.Format(time.RFC3339))},
			{DecodedData: `{"items":{"112233445566":{"at":"NOT_A_TIME"}}}`},
		})
		keys, nonTime := TimeShapedNoiseWithContextAt(r, now)
		for _, k := range keys {
			if strings.Contains(k, matcher.NoiseIDKey) {
				t.Fatalf("TimeShapedNoiseWithContextAt collapsed {id} across stream despite non-time sibling in msg 1: keys=%v nonTime=%v", keys, nonTime)
			}
		}
	})

	t.Run("WriteTimeBodyKeySafe blocks collapsed {id} key when existing regex or non-time sibling matches under concrete ID", func(t *testing.T) {
		if matcher.WriteTimeBodyKeySafe("items.{id}.at", map[string][]string{"body.items.a1b2c3d4e5f6.at": {"^2026-"}}, nil) {
			t.Fatal("WriteTimeBodyKeySafe allowed items.{id}.at despite existing regex under concrete ID key")
		}
		if matcher.WriteTimeBodyKeySafe("items.{id}.at", nil, []string{"items.a1b2c3d4e5f6.at"}) {
			t.Fatal("WriteTimeBodyKeySafe allowed items.{id}.at despite non-time sibling under concrete ID key")
		}
		if !matcher.WriteTimeBodyKeySafe("items.{id}.at", nil, []string{"items.a1b2c3d4e5f6.status"}) {
			t.Fatal("WriteTimeBodyKeySafe rejected safe items.{id}.at when sibling had unrelated leaf name")
		}
	})
}
