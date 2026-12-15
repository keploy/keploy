package replay

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/templates"
)

// The learn step reads a test's request body kept as its bytes (BodyRaw) by
// those bytes: a binary upload is refused for its media type, as on main,
// where its Body held them. Read through Body alone it was an empty body,
// read, holding no values, and the learn step went on (keploy/enterprise-ui#2331).
// One kept as its client sent it under a Content-Encoding is still encoded,
// and is not read either.
func TestTestRequestOfReadsABodyKeptAsBytes(t *testing.T) {
	upload := "\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff pack-7f3e"
	tc := &models.TestCase{Name: "put-e2e-packs-by-id-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{
		Method: "PUT", URL: "http://app/e2e/packs/abc",
		Header:  map[string]string{"Content-Type": "application/gzip"},
		BodyRaw: models.BinaryBytes(upload), BodyUndecoded: true,
	}}
	req := testRequestOf(&templates.Run{}, tc, "")
	var body *models.TestRequestPart
	for i := range req.Parts {
		if req.Parts[i].Name == "body" {
			body = &req.Parts[i]
		}
	}
	if req.Unread != "" || body == nil || body.Recorded != upload || body.Sent != upload {
		t.Fatalf("request unread=%q body=%+v, want the upload's bytes on both sides", req.Unread, body)
	}
	if e := learn.GivenRequest(req); !strings.Contains(e.Unread, `"application/gzip"`) {
		t.Fatalf("learn read the binary upload's request (unread %q), want it refused for its media type", e.Unread)
	}

	encoded := *tc
	encoded.HTTPReq.Header = map[string]string{"Content-Type": "application/x-protobuf", "Content-Encoding": "gzip"}
	if got := testRequestOf(&templates.Run{}, &encoded, ""); !strings.Contains(got.Unread, "still encoded") {
		t.Fatalf("an encoded body kept as sent was read: unread %q", got.Unread)
	}
}
