package grpc

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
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
		want := []string{"body.2", "body.3", "body.4", "body.5.6", "header.x-served-at"}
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
		if pass, _ := Match(tc, &later, map[string]map[string][]string{}, false, zap.NewNop(), false); pass {
			t.Fatal("the drift passed with no noise: the test proves nothing")
		}
	})
}
