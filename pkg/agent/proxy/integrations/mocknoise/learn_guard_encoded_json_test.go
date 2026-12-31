package mocknoise

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnGuard_EncodedJSONContainerRefused verifies that a JSON object or
// array wrapped inside hex or base64 encoding is never learned into
// Spec.ReqBodyNoise.
func TestLearnGuard_EncodedJSONContainerRefused(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	recJSON := `{"user":"alice","note":"old"}`
	liveJSON := `{"user":"bob","note":"new"}`
	recArr := `["alice","old"]`
	liveArr := `["bob","new"]`

	cases := []struct {
		name    string
		recVal  string
		liveVal string
	}{
		{
			name:    "HexPrefixedJSONObject",
			recVal:  "hex:" + hex.EncodeToString([]byte(recJSON)),
			liveVal: "hex:" + hex.EncodeToString([]byte(liveJSON)),
		},
		{
			name:    "RawHexJSONObject",
			recVal:  hex.EncodeToString([]byte(recJSON)),
			liveVal: hex.EncodeToString([]byte(liveJSON)),
		},
		{
			name:    "Base64StdJSONObject",
			recVal:  base64.StdEncoding.EncodeToString([]byte(recJSON)),
			liveVal: base64.StdEncoding.EncodeToString([]byte(liveJSON)),
		},
		{
			name:    "Base64RawURLJSONArray",
			recVal:  base64.RawURLEncoding.EncodeToString([]byte(recArr)),
			liveVal: base64.RawURLEncoding.EncodeToString([]byte(liveArr)),
		},
		{
			name:    "Base64PrefixedJSONObject",
			recVal:  "base64:" + base64.StdEncoding.EncodeToString([]byte(recJSON)),
			liveVal: "base64:" + base64.StdEncoding.EncodeToString([]byte(liveJSON)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recBody := `{"blob":"` + tc.recVal + `"}`
			liveBody := `{"blob":"` + tc.liveVal + `"}`
			eng := New(fixedDiffAdapter{path: "body.blob"}, true, false)
			m := newTestMock("enc-json-"+tc.name, recBody, ts)
			m.Kind = models.HTTP
			req := baseGuardReq(eng, ScopeOpenTest, liveBody, LearnCandidate{Mock: m, RecordedBody: []byte(recBody)})
			req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if bytes.Equal(body, []byte(liveBody)) {
					add("body.blob", tc.liveVal)
				} else {
					add("body.blob", tc.recVal)
				}
				return true
			}
			dec := EvaluateLearnGuard(req)
			if dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("%s: encoded JSON container must be refused with %s; got allowed=%v reason=%s drift=%v",
					tc.name, DenyUnsafePathOrValue, dec.Allowed, dec.Reason, dec.Drift)
			}
		})
	}
}
