package http

import (
	"context"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// TestR26_SigV4PresignedURLMatchesThroughLearnIndex verifies that a recorded
// AWS SigV4 presigned URL sharing its method and path with another GET mock on
// the same path (so learnIndex / learnOwned files the path bucket by
// learnPlainPrint) matches identically through the indexed and full-scan paths
// under KEPLOY_EXACT_VIEW_VERIFY=1:
//   - Case 1 (unchanged scope, new X-Amz-Date + X-Amz-Signature): matches
//   - Case 3 (another access key id): matches
//   - Case 4 (temporary credentials adding X-Amz-Security-Token): matches
//   - Case 2 (changed region eu-west-1): refused (empty group, no panic)
//   - Case 5 (presigned URL missing X-Amz-Signature): refused (empty group)
//   - Non-presigned GET on the same path: still matches its own recording
//
// Tested in both gen-index and shared+owned view-index modes and in reversed
// call order (presigned before non-presigned).
func TestR26_SigV4PresignedURLMatchesThroughLearnIndex(t *testing.T) {
	t.Setenv("KEPLOY_EXACT_VIEW_VERIFY", "1")
	presignedURL := func(akid, date, region, signature, sessionToken string) string {
		q := url.Values{}
		q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
		q.Set("X-Amz-Credential", akid+"/20261222/"+region+"/s3/aws4_request")
		q.Set("X-Amz-Date", date)
		q.Set("X-Amz-Expires", "900")
		q.Set("X-Amz-SignedHeaders", "host")
		q.Set("X-Amz-Signature", signature)
		q.Set("x-id", "GetObject")
		if sessionToken != "" {
			q.Set("X-Amz-Security-Token", sessionToken)
		}
		return "/keploy-e2e/a?" + q.Encode()
	}

	getHdr := func(date, signature string) map[string]string {
		return map[string]string{
			"Authorization":        sigV4("test", "20261222", "us-east-1", "s3", signed, signature),
			"X-Amz-Date":           date,
			"X-Amz-Content-Sha256": hashOf(""),
		}
	}

	for _, view := range []bool{false, true} {
		name := "gen"
		if view {
			name = "view"
		}
		t.Run(name, func(t *testing.T) {
			h, _, _ := learnOn(t)
			recGet := learnRecorded("mock-get", 0, "GET", "/keploy-e2e/a?x-id=GetObject", "",
				getHdr("20261222T232336Z", sig(1)), "hello a")
			recPresigned := learnRecorded("mock-presigned", 10*time.Millisecond, "GET",
				presignedURL("test", "20261222T232336Z", "us-east-1", sig(2), ""), "",
				map[string]string{}, "hello a")
			mocks := []*models.Mock{recGet, recPresigned}

			var db integrations.MockMemDb = newGenDb(mocks, nil)
			if view {
				db = newViewDb(mocks, nil)
			}

			queryGroup := func(r *req) []*models.Mock {
				lp := liveParts(context.Background(), r)
				n := h.newLearnNoise(models.OutgoingOptions{Learn: true}, nil, nil).withCall(context.Background(), lp)
				g, _, err := h.learnedGroupOf(context.Background(), db, db, nil, lp, n.shape(lp, sameDest), n, false)
				if err != nil {
					t.Fatalf("learnedGroupOf(%s): %v", r.url, err)
				}
				return g
			}

			// Warm genIndex (built on 2nd call at same generation) + test reversed order:
			// presigned call first, then non-presigned call.
			samePresigned := live("GET", presignedURL("test", "20261222T232348Z", "us-east-1", sig(3), ""), "", map[string]string{})
			_ = queryGroup(samePresigned)

			wantTiers := 1
			if view {
				wantTiers = 2
			}
			checkMatches := func(label string, r *req, wantName string) {
				t.Helper()
				g := queryGroup(r)
				if wantName == "" {
					if len(g) != 0 {
						t.Fatalf("%s: got %v, want empty (refusal)", label, strictNames(g))
					}
					return
				}
				if len(g) != wantTiers || g[0].Name != wantName {
					t.Fatalf("%s: got %v, want %d copies of %s", label, strictNames(g), wantTiers, wantName)
				}
			}

			checkMatches("1-unchanged-presigned", samePresigned, "mock-presigned")
			checkMatches("3-another-keyid", live("GET", presignedURL("other", "20261222T232349Z", "us-east-1", sig(4), ""), "", map[string]string{}), "mock-presigned")
			checkMatches("4-temp-credentials", live("GET", presignedURL("ASIATEMPORARY", "20261222T232350Z", "us-east-1", sig(5), "session-token-1"), "", map[string]string{}), "mock-presigned")
			checkMatches("2-wrong-region", live("GET", presignedURL("test", "20261222T232351Z", "eu-west-1", sig(6), ""), "", map[string]string{}), "")
			checkMatches("5-stripped-signature", live("GET", "/keploy-e2e/a?X-Amz-Algorithm=AWS4-HMAC-SHA256&x-id=GetObject", "", map[string]string{}), "")
			checkMatches("6-plain-get", live("GET", "/keploy-e2e/a?x-id=GetObject", "", getHdr("20261222T232352Z", sig(7))), "mock-get")
		})
	}
}
