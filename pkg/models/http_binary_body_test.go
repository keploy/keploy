package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	yamlLib "gopkg.in/yaml.v3"
)

func TestHTTPBinaryBodyRawRoundTripsLosslessly(t *testing.T) {
	// Include zstd frame magic (0x28 0xB5 0x2F 0xFD), NUL, and invalid UTF-8
	// bytes that encoding/json would corrupt into U+FFFD if stored in string Body.
	raw := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x80, 0xfe, 0xff, 0xc3, 0x28, 'o', 'k'}
	ts := time.Date(2026, 11, 30, 12, 0, 0, 123456789, time.UTC)

	origReq := HTTPReq{
		Method:        Method("POST"),
		ProtoMajor:    1,
		ProtoMinor:    1,
		URL:           "http://svc.local/items",
		Header:        map[string]string{"Content-Encoding": "zstd"},
		BodyRaw:       BinaryBytes(raw),
		BodyUndecoded: true,
		Timestamp:     ts,
	}
	origResp := HTTPResp{
		StatusCode:    200,
		StatusMessage: "OK",
		Header:        map[string]string{"Content-Encoding": "zstd"},
		BodyRaw:       BinaryBytes(raw),
		BodyUndecoded: true,
		Timestamp:     ts,
	}

	t.Run("JSON", func(t *testing.T) {
		jbReq, err := json.Marshal(origReq)
		require.NoError(t, err)
		require.NotContains(t, string(jbReq), "\ufffd")
		var gotReq HTTPReq
		require.NoError(t, json.Unmarshal(jbReq, &gotReq))
		require.True(t, gotReq.BodyUndecoded)
		require.Empty(t, gotReq.Body)
		require.Equal(t, BinaryBytes(raw), gotReq.BodyRaw)

		jbResp, err := json.Marshal(origResp)
		require.NoError(t, err)
		require.NotContains(t, string(jbResp), "\ufffd")
		var gotResp HTTPResp
		require.NoError(t, json.Unmarshal(jbResp, &gotResp))
		require.True(t, gotResp.BodyUndecoded)
		require.Empty(t, gotResp.Body)
		require.Equal(t, BinaryBytes(raw), gotResp.BodyRaw)
	})

	t.Run("YAML", func(t *testing.T) {
		ybReq, err := yamlLib.Marshal(origReq)
		require.NoError(t, err)
		require.NotContains(t, string(ybReq), "\ufffd")
		require.Contains(t, string(ybReq), "body_raw:")
		var gotReq HTTPReq
		require.NoError(t, yamlLib.Unmarshal(ybReq, &gotReq))
		require.True(t, gotReq.BodyUndecoded)
		require.Empty(t, gotReq.Body)
		require.Equal(t, BinaryBytes(raw), gotReq.BodyRaw)

		ybResp, err := yamlLib.Marshal(origResp)
		require.NoError(t, err)
		require.NotContains(t, string(ybResp), "\ufffd")
		require.Contains(t, string(ybResp), "body_raw:")
		var gotResp HTTPResp
		require.NoError(t, yamlLib.Unmarshal(ybResp, &gotResp))
		require.True(t, gotResp.BodyUndecoded)
		require.Empty(t, gotResp.Body)
		require.Equal(t, BinaryBytes(raw), gotResp.BodyRaw)
	})

	t.Run("BSON", func(t *testing.T) {
		bbReq, err := bson.Marshal(origReq)
		require.NoError(t, err)
		var gotReq HTTPReq
		require.NoError(t, bson.Unmarshal(bbReq, &gotReq))
		require.True(t, gotReq.BodyUndecoded)
		require.Empty(t, gotReq.Body)
		require.Equal(t, BinaryBytes(raw), gotReq.BodyRaw)

		bbResp, err := bson.Marshal(origResp)
		require.NoError(t, err)
		var gotResp HTTPResp
		require.NoError(t, bson.Unmarshal(bbResp, &gotResp))
		require.True(t, gotResp.BodyUndecoded)
		require.Empty(t, gotResp.Body)
		require.Equal(t, BinaryBytes(raw), gotResp.BodyRaw)
	})

	t.Run("Gob", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, gob.NewEncoder(&buf).Encode(origResp))
		var gotResp HTTPResp
		require.NoError(t, gob.NewDecoder(&buf).Decode(&gotResp))
		require.True(t, gotResp.BodyUndecoded)
		require.Empty(t, gotResp.Body)
		require.Equal(t, BinaryBytes(raw), gotResp.BodyRaw)
	})
}
