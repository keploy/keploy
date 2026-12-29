package replay

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestTestSetSummaryConsoleLines_BothModes pins the keploy test console wiring
// for both outgoing request excusal lines (HeaderExcusedLines) and response
// env-rewrite excusal lines (ResponseEnvExcusedLine), ensuring each test's
// last cycle emits value-free lines and clean runs emit none.
func TestTestSetSummaryConsoleLines_BothModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			// Clean run with no excusals produces no console lines.
			clean := []models.TestResult{
				{TestCaseID: "test-clean"},
			}
			if got := testSetSummaryConsoleLines(clean); len(got) != 0 {
				t.Fatalf("clean run emitted unexpected console lines: %v", got)
			}

			// Multi-cycle test: only the last cycle for test-1 is emitted,
			// containing both HeaderExcusedLines and ResponseEnvExcusedLine.
			results := []models.TestResult{
				{
					TestCaseID: "test-1",
					Answers: []models.UnmatchedCall{
						{
							Protocol:      "HTTP",
							ActualSummary: "GET /stale-cycle",
							ClosestMock:   "mock-stale",
							Answer:        models.AnswerHeaderExcused,
							Differs:       []string{"header.x-stale"},
						},
					},
					Result: models.Result{
						EnvNoise: []models.EnvNoiseHit{
							{Field: "header.x-stale-resp", EnvKey: "STALE_KEY"},
						},
					},
				},
				{
					TestCaseID: "test-1",
					Answers: []models.UnmatchedCall{
						{
							Protocol:      "HTTP",
							ActualSummary: "POST /v1/orders",
							ClosestMock:   "mock-orders-1",
							Answer:        models.AnswerHeaderExcused,
							Differs:       []string{"body", "header.x-pod-name", "path"},
							FieldReasons: []models.FieldReason{
								{Field: "body", Why: "pod_identity_value: substituted by CLOUD_VPC"},
								{Field: "header.x-pod-name", Why: "pod_identity_value: substituted by POD_NAME"},
								{Field: "path", Why: "pod_identity_value: substituted by POD_NAME"},
							},
						},
					},
					Result: models.Result{
						EnvNoise: []models.EnvNoiseHit{
							{Field: "header.x-served-by", EnvKey: "HOSTNAME"},
							{Field: "body.host", EnvKey: "POD_NAME"},
						},
					},
				},
			}

			lines := testSetSummaryConsoleLines(results)
			if len(lines) != 2 {
				t.Fatalf("got %d console lines (%v), want 2 (outgoing excusal + response env excusal)", len(lines), lines)
			}

			joined := strings.Join(lines, "\n")
			if strings.Contains(joined, "stale") || strings.Contains(joined, "STALE_KEY") {
				t.Fatalf("earlier cycle must not appear in summary lines: %v", lines)
			}
			// Outgoing request excusal line.
			if !strings.Contains(lines[0], "test-1") ||
				!strings.Contains(lines[0], "mock-orders-1") ||
				!strings.Contains(lines[0], "header.x-pod-name") ||
				!strings.Contains(lines[0], "path") {
				t.Fatalf("unexpected outgoing excusal console line: %q", lines[0])
			}
			// Response env-rewrite excusal line.
			if !strings.Contains(lines[1], "test-1") ||
				!strings.Contains(lines[1], "header.x-served-by") ||
				!strings.Contains(lines[1], "HOSTNAME") ||
				!strings.Contains(lines[1], "body.host") ||
				!strings.Contains(lines[1], "POD_NAME") {
				t.Fatalf("unexpected response env excusal console line: %q", lines[1])
			}
		})
	}
}

func TestTestSetSummaryConsoleLines_MatchNotices(t *testing.T) {
	results := []models.TestResult{
		{
			TestCaseID: "post-cluster-login-1",
			Result: models.Result{
				MatchNotices: []string{"same token, signed again (body.token)"},
			},
		},
	}
	lines := testSetSummaryConsoleLines(results)
	if len(lines) != 1 {
		t.Fatalf("got %d console lines (%v), want 1", len(lines), lines)
	}
	want := "post-cluster-login-1: match notice: same token, signed again (body.token)"
	if lines[0] != want {
		t.Fatalf("got %q, want %q", lines[0], want)
	}
}

func makeReplayNoticeTestJWT(t *testing.T, claims map[string]interface{}, secret string) string {
	t.Helper()
	hb, err := json.Marshal(map[string]interface{}{"alg": "HS256", "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	hp := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(hp))
	return hp + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestReplayerComparePaths_PrintSignedJWTMatchNotices(t *testing.T) {
	recTok := makeReplayNoticeTestJWT(t, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700000000)}, "k1")
	liveTok := makeReplayNoticeTestJWT(t, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700014400)}, "k2")

	t.Run("http_compareHTTPRespForReplay_prints_notice_beside_pass_line", func(t *testing.T) {
		var buf bytes.Buffer
		r := &Replayer{
			logger:  zap.NewNop(),
			config:  config.New(),
			console: &buf,
		}
		tc := &models.TestCase{
			Name: "post-cluster-login-1",
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"token":"` + recTok + `"}`,
			},
		}
		actual := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"token":"` + liveTok + `"}`,
		}
		pass, res := r.compareHTTPRespForReplay(tc, actual, "ts-1", true)
		if !pass {
			t.Fatal("expected HTTP compareHTTPRespForReplay to pass on re-signed JWT")
		}
		if res == nil || len(res.MatchNotices) == 0 {
			t.Fatalf("expected MatchNotices on HTTP result, got %+v", res)
		}
		if !strings.Contains(buf.String(), "same token, signed again") {
			t.Fatalf("expected HTTP console output to print notice beside pass line, got %q", buf.String())
		}
	})

	t.Run("grpc_compareGRPCWithSchemas_prints_notice_beside_pass_line", func(t *testing.T) {
		var buf bytes.Buffer
		r := &Replayer{
			logger:  zap.NewNop(),
			config:  config.New(),
			console: &buf,
		}
		expBody := `{"token":"` + recTok + `"}`
		actBody := `{"token":"` + liveTok + `"}`
		tc := &models.TestCase{
			Name: "grpc-login-1",
			GrpcResp: models.GrpcResp{
				Body:     models.GrpcLengthPrefixedMessage{DecodedData: expBody, MessageLength: uint32(len(expBody))},
				Headers:  models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{}},
				Trailers: models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
			},
		}
		actual := &models.GrpcResp{
			Body:     models.GrpcLengthPrefixedMessage{DecodedData: actBody, MessageLength: uint32(len(actBody))},
			Headers:  models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{}},
			Trailers: models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		}
		pass, res := r.compareGRPCWithSchemas(tc, actual, "ts-1", true, false, false)
		if !pass {
			t.Fatal("expected gRPC compareGRPCWithSchemas to pass on re-signed JWT")
		}
		if res == nil || len(res.MatchNotices) == 0 {
			t.Fatalf("expected MatchNotices on gRPC result, got %+v", res)
		}
		if !strings.Contains(buf.String(), "same token, signed again") {
			t.Fatalf("expected gRPC console output to print notice beside pass line, got %q", buf.String())
		}
	})
}
