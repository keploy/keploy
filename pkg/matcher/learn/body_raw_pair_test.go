package learn

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// Two uploads to one URL, each a body kept as its bytes, pair by those bytes:
// their Body is empty on both sides, so read alone it tied every upload and
// the first recorded one won (keploy/enterprise-ui#2331). IncomingRequest
// reads the body by its bytes too.
func TestPairCaseTellsBodiesKeptAsBytesApart(t *testing.T) {
	upload := func(b string) *models.HTTPReq {
		return &models.HTTPReq{Method: "PUT", URL: "http://app/e2e/packs/x",
			Header: map[string]string{"Content-Type": "application/gzip"}, BodyRaw: []byte(b), BodyUndecoded: true}
	}
	packA, packB := "\x1f\x8b\x08\x00 pack-a-7f3e \xff", "\x1f\x8b\x08\x00 pack-b-91c4 \xff"
	cases := []ClientCase{{Name: "put-a", Req: upload(packA)}, {Name: "put-b", Req: upload(packB)}}

	i, ok := PairCase(cases, make([]bool, len(cases)), upload(packB), true)
	if !ok || cases[i].Name != "put-b" {
		t.Fatalf("pack B paired with %q (ok=%v), want put-b", cases[max(i, 0)].Name, ok)
	}

	req := IncomingRequest("put-b", cases[1].Req, upload(packB))
	for _, p := range req.Parts {
		if p.Name == "body" {
			if p.Recorded != packB || p.Sent != packB {
				t.Fatalf("body part = %q / %q, want the upload's bytes on both sides", p.Recorded, p.Sent)
			}
			return
		}
	}
	t.Fatalf("no body part in %+v", req.Parts)
}
