package grpc

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func makeGRPCTestJWT(t *testing.T, claims map[string]interface{}, secret string) string {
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

func TestMatch_JSONSignedJWTResignedEmitsNotice(t *testing.T) {
	recTok := makeGRPCTestJWT(t, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700000000)}, "k1")
	liveTok := makeGRPCTestJWT(t, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700014400)}, "k2")
	otherCompTok := makeGRPCTestJWT(t, map[string]interface{}{"cid": "comp-2", "userId": "u-1", "exp": int64(1700014400)}, "k2")

	makePair := func(expBody, actBody string) (*models.TestCase, *models.GrpcResp) {
		tc := &models.TestCase{
			Name: "grpc-login-1",
			GrpcResp: models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{
					DecodedData:   expBody,
					MessageLength: uint32(len(expBody)),
				},
				Headers:  models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{}},
				Trailers: models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
			},
		}
		act := &models.GrpcResp{
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData:   actBody,
				MessageLength: uint32(len(actBody)),
			},
			Headers:  models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}, OrdinaryHeaders: map[string]string{}},
			Trailers: models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		}
		return tc, act
	}

	t.Run("resigned JWT passes with visible notice", func(t *testing.T) {
		tc, act := makePair(`{"token":"`+recTok+`"}`, `{"token":"`+liveTok+`"}`)
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		var out bytes.Buffer

		pass, res := Match(tc, act, nil, false, logger, true, WithConsole(&out))
		if !pass {
			t.Fatal("expected gRPC JSON re-signed JWT to pass")
		}
		if res == nil || len(res.MatchNotices) == 0 || !strings.Contains(res.MatchNotices[0], "same token, signed again") {
			t.Fatalf("expected MatchNotices to record notice, got %+v", res)
		}
		foundInfo := false
		for _, entry := range logs.All() {
			if entry.Message == "same token, signed again" {
				foundInfo = true
				break
			}
		}
		if !foundInfo {
			t.Fatalf("expected Info log %q, got %v", "same token, signed again", logs.All())
		}
		if !strings.Contains(out.String(), "same token, signed again") {
			t.Fatalf("expected console output to contain notice, got %q", out.String())
		}
	})

	t.Run("different company JWT fails without notice", func(t *testing.T) {
		tc, act := makePair(`{"token":"`+recTok+`"}`, `{"token":"`+otherCompTok+`"}`)
		pass, res := Match(tc, act, nil, false, zap.NewNop(), false)
		if pass {
			t.Fatal("expected gRPC JSON JWT with different company to fail")
		}
		if res != nil && len(res.MatchNotices) > 0 {
			t.Fatalf("failed gRPC case must not carry MatchNotices, got %v", res.MatchNotices)
		}
	})
}
