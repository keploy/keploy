package mock

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestReplayedCaseIsComparedWithEndpointNoise(t *testing.T) {
	cfg := &config.Config{}
	cfg.Test.GlobalNoise.Endpoints = []config.EndpointNoise{{Method: "GET", Path: "/version", Body: config.Noise{"version": {}}}}
	m := &mockService{config: cfg, logger: zap.NewNop()}
	tc := &models.TestCase{
		HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://api/version"},
		HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"version":"a"}`},
	}
	if pass, _ := m.compareCase(tc, &models.HTTPResp{StatusCode: 200, Body: `{"version":"b"}`}); !pass {
		t.Fatal("the endpoint rule was not applied")
	}
	tc.HTTPReq.URL = "http://api/charts"
	if pass, _ := m.compareCase(tc, &models.HTTPResp{StatusCode: 200, Body: `{"version":"b"}`}); pass {
		t.Fatal("another endpoint's version was ignored")
	}
}

// A replayed case's result is uploaded, so it carries its protobuf bodies as
// text, as a test's does.
func TestReplayedCaseCarriesItsProtobufBodiesAsText(t *testing.T) {
	header := map[string]string{"Content-Type": "application/x-protobuf"}
	m := &mockService{config: &config.Config{}, logger: zap.NewNop()}
	_, res := m.compareCase(&models.TestCase{
		HTTPReq:  models.HTTPReq{Method: "POST", URL: "http://api/cart", Header: header, Body: "\x08\x07"},
		HTTPResp: models.HTTPResp{StatusCode: 200, Header: header, Body: "\x10\xc8\x01"},
	}, &models.HTTPResp{StatusCode: 200, Header: header, Body: "\x10\xc9\x01"})
	if want := (models.ProtobufText{Request: "1: 7", Expected: "2: 200", Actual: "2: 201"}); res.ProtobufText == nil || *res.ProtobufText != want {
		t.Errorf("got %+v, want %+v", res.ProtobufText, want)
	}
}
