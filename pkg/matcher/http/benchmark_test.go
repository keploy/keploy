package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Replay hot-path benchmarks (PERF-03): the matcher runs once per
// outgoing call per test, so its cost multiplies by suite size. These
// pin the current cost of the three entry points replay drives most
// (Match, CompareHTTPResp, AbsMatch) on a realistic ~1KB JSON body
// with one learned-noise field. Run with:
//
//	go test ./pkg/matcher/http/ -run '^$' -bench . -benchmem
var benchMatchSink bool

const benchJSONBody = `{"id":1001,"name":"widget","enabled":true,"price":19.99,` +
	`"tags":["alpha","beta","gamma","delta"],"owner":{"login":"octocat","id":42},` +
	`"items":[{"sku":"a1","qty":2},{"sku":"b2","qty":5},{"sku":"c3","qty":1}],` +
	`"note":"a representative recorded response body used to cost the matcher"}`

const benchJSONBodyReplay = `{"id":2002,"name":"widget","enabled":true,"price":19.99,` +
	`"tags":["alpha","beta","gamma","delta"],"owner":{"login":"octocat","id":42},` +
	`"items":[{"sku":"a1","qty":2},{"sku":"b2","qty":5},{"sku":"c3","qty":1}],` +
	`"note":"a representative recorded response body used to cost the matcher"}`

func BenchmarkMatch(b *testing.B) {
	logger := zap.NewNop()
	tc := absTestCase(benchJSONBody, map[string][]string{"body": []string{"id"}})
	actual := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       benchJSONBodyReplay,
	}
	noiseConfig := map[string]map[string][]string{"body": {"id": {}}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok, _ := Match(tc, actual, noiseConfig, false, false, logger, false)
		benchMatchSink = ok
	}
}

func BenchmarkCompareHTTPResp(b *testing.B) {
	logger := zap.NewNop()
	recorded := absTestCase(benchJSONBody, map[string][]string{"body": []string{"id"}})
	actual := absTestCase(benchJSONBodyReplay, map[string][]string{"body": []string{"id"}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok, _ := CompareHTTPResp(recorded, actual, models.GlobalNoise{}, false, logger)
		benchMatchSink = ok
	}
}

func BenchmarkAbsMatch(b *testing.B) {
	logger := zap.NewNop()
	recorded := absTestCase(benchJSONBody, map[string][]string{"body": []string{"id"}})
	actual := absTestCase(benchJSONBodyReplay, map[string][]string{"body": []string{"id"}})
	// AbsMatch stamps its dummy test-id headers into the recorded
	// case's request headers; real recordings always carry the map.
	recorded.HTTPReq.Header = map[string]string{"Accept": "application/json"}
	actual.HTTPReq.Header = map[string]string{"Accept": "application/json"}
	noiseConfig := map[string]map[string][]string{"body": {"id": {}}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok, _, _, _ := AbsMatch(recorded, actual, noiseConfig, false, logger)
		benchMatchSink = ok
	}
}
