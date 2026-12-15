package testdb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A request body kept as its bytes (BodyRaw, BodyUndecoded) over 1 MB goes to
// an asset beside the test case, as a text body does, and keeps BodyUndecoded
// so the replay sends the asset as it is (keploy/enterprise-ui#2331). Its Body
// is empty, so a check on Body alone left a 2 MiB upload inline in the test
// file as base64, and made it a curl too.
func TestABodyKeptAsBytesOverOneMBGoesToAnAsset(t *testing.T) {
	upload := bytes.Repeat([]byte{0x1f, 0x8b, 0x08, 0x00, 0xff, 0x81}, (2<<20)/6+1)
	dir := t.TempDir()
	ts := New(zap.NewNop(), dir)
	ctx := context.Background()
	tc := &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Noise: map[string][]string{},
		HTTPReq: models.HTTPReq{Method: "PUT", URL: "http://app/e2e/packs/abc",
			Header: map[string]string{"Content-Type": "application/gzip"}, BodyRaw: upload, BodyUndecoded: true},
		HTTPResp: models.HTTPResp{StatusCode: 201, Body: `{"existed":false}`},
	}
	require.NoError(t, ts.InsertTestCase(ctx, tc, "test-set-0", false))

	names := storedTests(t, dir)
	require.Len(t, names, 1)
	info, err := os.Stat(filepath.Join(dir, "test-set-0", "tests", names[0]))
	require.NoError(t, err)
	require.Less(t, info.Size(), int64(64<<10), "the upload stayed inline in the test file")

	read, err := ts.GetTestCases(ctx, "test-set-0")
	require.NoError(t, err)
	require.Len(t, read, 1)
	req := read[0].HTTPReq
	require.NotEmpty(t, req.BodyRef.Path, "no asset named")
	require.True(t, req.BodyUndecoded, "the asset would be compressed again or read as text at replay")
	require.Empty(t, req.BodyRaw)
	require.Equal(t, int64(len(upload)), req.BodyRef.Size)
	asset, err := os.ReadFile(filepath.Join(dir, req.BodyRef.Path))
	require.NoError(t, err)
	require.True(t, bytes.Equal(asset, upload), "the asset is not the upload's bytes")
	require.Empty(t, read[0].Curl, "a body over 1 MB gets no curl")
}
