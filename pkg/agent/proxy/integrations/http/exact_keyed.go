package http

import (
	"encoding/binary"
	"hash/maphash"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// requestIndex files each HTTP recording under its request: its method, its
// recorded path and its body (requestKey). With the proven switch off, the
// exact-body pass of a call (keyedExactBody) reads the recordings filed under
// the call's own request, not the whole pool, so a call costs the same in a
// set of ten recordings or of ten thousand.
var requestIndex = &integrations.MockIndex{Keys: requestKeys}

// requestSeed seeds requestKey's body hash. Keys live as long as the process,
// as the stores' indexes do.
var requestSeed = maphash.MakeSeed()

// requestKeys is requestIndex's key of m: none for a mock that is not an HTTP
// recording, or whose URL does not parse, which no call's path matches
// (MatchURLPath).
func requestKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
		return nil
	}
	path, ok := recordedURLPath(m.Spec.HTTPReq.URL)
	if !ok {
		return nil
	}
	return []string{requestKey(string(m.Spec.HTTPReq.Method), path, maphash.String(requestSeed, m.Spec.HTTPReq.EffectiveBody()))}
}

// requestKey is the key of a request by its method, its path and its body's
// hash. A method holds no space and the hash is the last 8 bytes, so no two
// requests that differ in any of the three share a key unless their bodies'
// hashes do; a reader compares the bodies themselves.
func requestKey(method, path string, body uint64) string {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], body)
	return method + " " + path + "\x00" + string(b[:])
}
