package mockdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func validHTTPMock(name string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			HTTPReq:          &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "http://example.com/ok"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
}

func malformedSpecCases(at time.Time) []struct {
	name string
	mock *models.Mock
} {
	return []struct {
		name string
		mock *models.Mock
	}{
		{
			name: "nil mock",
			mock: nil,
		},
		{
			name: "http nil request",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-http-req",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					HTTPResp:         &models.HTTPResp{StatusCode: 200},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
		{
			name: "http nil response",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-http-resp",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://example.com/x"},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
		{
			name: "grpc nil request",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-grpc-req",
				Kind:    models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCResp:         &models.GrpcResp{},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
		{
			name: "grpc nil response",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-grpc-resp",
				Kind:    models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCReq:          &models.GrpcReq{},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
		{
			name: "http2 nil request",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-http2-req",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
		{
			name: "http2 nil response",
			mock: &models.Mock{
				Version: models.GetVersion(),
				Name:    "bad-http2-resp",
				Kind:    models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/v1/x"},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
				},
			},
		},
	}
}

// Malformed mocks missing required kind-specific spec pointers must be refused
// with ErrMockMalformed (never dereferencing nil) across every encoder and
// storage format (YAML in-place, YAML node, JSON, and gob), in both proven modes.
func TestMalformedMockSpecRefusedWithoutPanic(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			for _, tc := range malformedSpecCases(at) {
				t.Run(tc.name, func(t *testing.T) {
					if _, _, err := encodeMockInPlace(tc.mock); !errors.Is(err, models.ErrMockMalformed) {
						t.Fatalf("encodeMockInPlace(%s) err = %v, want ErrMockMalformed", tc.name, err)
					}
					if _, err := EncodeMock(tc.mock, zap.NewNop()); !errors.Is(err, models.ErrMockMalformed) {
						t.Fatalf("EncodeMock(%s) err = %v, want ErrMockMalformed", tc.name, err)
					}
					if _, _, err := EncodeMockJSON(tc.mock, zap.NewNop()); !errors.Is(err, models.ErrMockMalformed) {
						t.Fatalf("EncodeMockJSON(%s) err = %v, want ErrMockMalformed", tc.name, err)
					}
				})
			}

			for _, mode := range []struct {
				name   string
				format yaml.Format
				env    string
			}{
				{name: "yaml", format: yaml.FormatYAML, env: "yaml"},
				{name: "json", format: yaml.FormatJSON, env: "json"},
				{name: "gob", format: yaml.FormatYAML, env: "gob"},
			} {
				t.Run("InsertMock_"+mode.name, func(t *testing.T) {
					t.Setenv("KEPLOY_MOCK_FORMAT", mode.env)
					dir := t.TempDir()
					core, logs := observer.New(zapcore.WarnLevel)
					ys := NewWithFormat(zap.New(core), dir, "mocks", mode.format)
					t.Cleanup(func() { _ = ys.Close() })

					// Insert valid mock before malformed batch.
					if err := ys.InsertMock(context.Background(), validHTTPMock("before", at), "test-set-0"); err != nil {
						t.Fatalf("insert valid mock before: %v", err)
					}
					for _, tc := range malformedSpecCases(at) {
						var m *models.Mock
						if tc.mock != nil {
							cp := *tc.mock
							m = &cp
						}
						err := ys.InsertMock(context.Background(), m, "test-set-0")
						if !errors.Is(err, models.ErrMockEncode) || !errors.Is(err, models.ErrMockMalformed) {
							t.Fatalf("InsertMock(%s, %s) = %v, want ErrMockEncode + ErrMockMalformed", mode.name, tc.name, err)
						}
					}
					// Insert valid mock after malformed batch to prove the store stays healthy.
					if err := ys.InsertMock(context.Background(), validHTTPMock("after", at.Add(time.Second)), "test-set-0"); err != nil {
						t.Fatalf("insert valid mock after: %v", err)
					}
					if err := ys.Close(); err != nil {
						t.Fatalf("Close: %v", err)
					}

					got, err := ys.GetUnFilteredMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
					if err != nil {
						t.Fatalf("GetUnFilteredMocks: %v", err)
					}
					if len(got) != 2 {
						t.Fatalf("read back %d mocks, want only the 2 valid mocks", len(got))
					}
					if logs.Len() < len(malformedSpecCases(at)) {
						t.Fatalf("expected >= %d malformed-mock warnings, got %d", len(malformedSpecCases(at)), logs.Len())
					}
					for _, entry := range logs.All() {
						if gotCode := entry.ContextMap()["warningCode"]; gotCode != models.CaptureWarningMalformedMock {
							t.Fatalf("warning log missing warningCode=%q: %+v", models.CaptureWarningMalformedMock, entry.ContextMap())
						}
					}
				})
			}
		})
	}
}
