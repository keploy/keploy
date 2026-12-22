package http

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestR24_SigV4PresignedURLReSignedInSameSecondAsPutObject verifies that a
// presigned AWS SigV4 URL re-signed with the same credential scope is excused
// by the SigV4 grammar during the learn pass (so X-Amz-Date does not get bound
// as a cross-call variable to an earlier PutObject's header.X-Amz-Date minted
// in the same second), replays cleanly when the two calls fall in different
// seconds, and refuses a presigned URL whose region or service changed.
func TestR24_SigV4PresignedURLReSignedInSameSecondAsPutObject(t *testing.T) {
	putBody := `{"item":"pen"}`
	putHdr := func(date, region, service, signature string) map[string]string {
		return map[string]string{
			"Authorization":        sigV4("AKID", "20261015", region, service, signed, signature),
			"X-Amz-Date":           date,
			"X-Amz-Content-Sha256": hashOf(putBody),
			"Content-Type":         "application/json",
		}
	}
	presignedURL := func(date, region, service, signature string) string {
		return "/bucket/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256" +
			"&X-Amz-Credential=AKID%2F20261015%2F" + region + "%2F" + service + "%2Faws4_request" +
			"&X-Amz-Date=" + date +
			"&X-Amz-Expires=900" +
			"&X-Amz-SignedHeaders=host" +
			"&X-Amz-Signature=" + signature
	}

	rec := func() []*models.Mock {
		return []*models.Mock{
			learnRecorded("mock-put", 0, "PUT", "/bucket/obj", putBody,
				putHdr("20261015T101010Z", "us-east-1", "s3", sig(1)), `{"ok":true}`),
			learnRecorded("mock-presigned", 10*time.Millisecond, "GET",
				presignedURL("20261015T101010Z", "us-east-1", "s3", sig(2)), "",
				map[string]string{}, `{"ok":true}`),
		}
	}

	// Both calls during the learn round are signed in the same second (101533Z).
	learnCalls := []*req{
		live("PUT", "/bucket/obj", putBody, putHdr("20261015T101533Z", "us-east-1", "s3", sig(3))),
		live("GET", presignedURL("20261015T101533Z", "us-east-1", "s3", sig(4)), "", map[string]string{}),
	}
	consumed := fullRound(t, rec(), learnCalls)
	mocks := learnedOnto(rec(), consumed)

	if len(mocks[1].Spec.Variables) != 0 || len(mocks[1].Spec.ReqBodyNoise) != 0 {
		t.Fatalf("presigned GET learned Variables=%v ReqBodyNoise=%v; want neither (SigV4 presigned query params excused by grammar)",
			mocks[1].Spec.Variables, mocks[1].Spec.ReqBodyNoise)
	}

	// Replay where PUT and presigned GET land in DIFFERENT seconds must succeed.
	replayCalls := []*req{
		live("PUT", "/bucket/obj", putBody, putHdr("20261015T102001Z", "us-east-1", "s3", sig(5))),
		live("GET", presignedURL("20261015T102003Z", "us-east-1", "s3", sig(6)), "", map[string]string{}),
	}
	hdrNoise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{}).Header
	replayDB := &varDb{perTest: append([]*models.Mock(nil), mocks...)}
	for i, c := range replayCalls {
		ok, _, diag, err := newHTTP().match(context.Background(), c, replayDB, hdrNoise, nil, nil, true)
		if err != nil || !ok {
			t.Fatalf("replay call %d failed after learn: ok=%v err=%v diag=%+v", i, ok, err, diag)
		}
	}

	// Presigned GET signed for a different region must be refused.
	db := &varDb{perTest: []*models.Mock{mocks[1]}}
	if ok, _, _, err := newHTTP().match(context.Background(), live("GET", presignedURL("20261015T102003Z", "eu-west-1", "s3", sig(7)), "", map[string]string{}), db, hdrNoise, nil, nil, true); err != nil || ok {
		t.Fatalf("presigned GET with changed region eu-west-1: ok=%v err=%v; want refusal", ok, err)
	}
}
