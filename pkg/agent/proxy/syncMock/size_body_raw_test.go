package manager

import (
	"bytes"
	"testing"
	"time"
)

// A body kept as its bytes counts toward the hold's byte bound as a text body
// does: a binary upload holds its whole payload in BodyRaw, and counted as
// about 512 bytes, a burst of them passed the bound unseen
// (keploy/enterprise-ui#2331).
func TestTestCaseSizeCountsBodiesKeptAsBytes(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	tc := heldTC("upload", t0)
	tc.HTTPReq.BodyRaw = bytes.Repeat([]byte{0xff}, 2<<20)
	tc.HTTPReq.BodyUndecoded = true
	tc.HTTPResp.BodyRaw = bytes.Repeat([]byte{0x81}, 1<<20)
	tc.HTTPResp.BodyUndecoded = true
	if got, want := testCaseSize(tc), int64(3<<20); got < want {
		t.Fatalf("testCaseSize = %d, want at least the %d bytes its bodies hold", got, want)
	}
}
