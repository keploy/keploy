package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	yamlLib "gopkg.in/yaml.v3"
)

func framesOnlyResp() HTTPResp {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/x-ndjson"},
		Timestamp:  t0,
		StreamBody: []HTTPStreamChunk{
			{TS: t0, Data: []HTTPStreamDataField{{Key: "raw", Value: `{"n":1}`}}},
			{TS: t0.Add(time.Second), Data: []HTTPStreamDataField{{Key: "raw", Value: `{"n":2}`}}},
		},
	}
}

// A response whose frames are its source reads as the flat body they make,
// even when Body was never filled in.
func TestBodyIsDerivedFromFrames(t *testing.T) {
	resp := framesOnlyResp()
	require.True(t, resp.HasFrames())
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.EffectiveBody())
	assert.Equal(t, []byte("{\"n\":1}\n{\"n\":2}"), resp.EffectiveBodyBytes())

	resp.Body = "stale"
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText(), "the frames outvote a stale Body")
	resp.SyncBody()
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.Body)
}

// JSON carries the body alone: a response whose body is left to its frames
// writes their flat body, and reading JSON back drops stale frames.
func TestJSONCarriesFramesSourceBody(t *testing.T) {
	resp := framesOnlyResp()
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	var carried HTTPResp
	require.NoError(t, json.Unmarshal(raw, &carried))
	assert.Empty(t, carried.StreamBody)
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", carried.Body)
}

func TestJSONUnmarshalDropsFrames(t *testing.T) {
	resp := framesOnlyResp()
	resp.Body = `{"ok":true}`
	js := []byte(`{"status_code":200,"header":{},"body":"{\"ok\":true}"}`)
	require.NoError(t, resp.UnmarshalJSON(js))
	assert.Empty(t, resp.StreamBody)
	assert.Equal(t, `{"ok":true}`, resp.BodyText())
}

// BSON writes the body beside the frames for one release, so a reader that
// predates the frames still reads it, and it is the frames' body even when
// Body is stale. Reading a document that holds both uses the frames as its
// source and derives Body from them.
func TestBSONKeepsBodyBesideFramesForOldReaders(t *testing.T) {
	resp := framesOnlyResp()
	resp.Body = "stale"
	raw, err := bson.Marshal(resp)
	require.NoError(t, err)
	var doc bson.M
	require.NoError(t, bson.Unmarshal(raw, &doc))
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", doc["body"], "Body beside the frames is not their body: %+v", doc)
	assert.NotEmpty(t, doc["streambody"])

	// A reader that knows only Body, as one written before the frames does.
	var oldReader struct {
		Body string `bson:"body"`
	}
	require.NoError(t, bson.Unmarshal(raw, &oldReader))
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", oldReader.Body)

	var back HTTPResp
	require.NoError(t, bson.Unmarshal(raw, &back))
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", back.Body)
	assert.Len(t, back.StreamBody, 2)

	plain := HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: `{"ok":true}`}
	raw, err = bson.Marshal(plain)
	require.NoError(t, err)
	doc = nil
	require.NoError(t, bson.Unmarshal(raw, &doc))
	_, hasStream := doc["streambody"]
	assert.False(t, hasStream, "a response with no frames wrote StreamBody: %+v", doc)
	assert.Equal(t, `{"ok":true}`, doc["body"])

	// An older document holding both copies, Body stale.
	legacy, err := bson.Marshal(httpRespBSON{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/x-ndjson"},
		Body:       "stale body",
		StreamBody: parseRawBodyToChunks("{\"a\":1}\n{\"b\":2}", time.Time{}, true),
	})
	require.NoError(t, err)
	var got HTTPResp
	require.NoError(t, bson.Unmarshal(legacy, &got))
	assert.Equal(t, "{\"a\":1}\n{\"b\":2}", got.Body)
	assert.Len(t, got.StreamBody, 2)

	// A recording made before framing has Body only, and keeps it.
	oldDoc, err := bson.Marshal(bson.D{{Key: "statuscode", Value: int32(200)}, {Key: "body", Value: "before frames"}})
	require.NoError(t, err)
	var old HTTPResp
	require.NoError(t, bson.Unmarshal(oldDoc, &old))
	assert.Equal(t, "before frames", old.Body)
	assert.Empty(t, old.StreamBody)
}

// SetBody replaces the source of a framed response: its frames are split from
// the new body with their recorded times, and YAML writes the new frames.
func TestSetBodyReframesAndKeepsTimes(t *testing.T) {
	resp := HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "text/event-stream"},
		Timestamp:  time.Unix(1, 0).UTC(),
		StreamBody: []HTTPStreamChunk{
			{TS: time.Unix(2, 0).UTC(), Data: []HTTPStreamDataField{{Key: "data", Value: "a"}}},
			{TS: time.Unix(3, 0).UTC(), Data: []HTTPStreamDataField{{Key: "data", Value: "b"}}},
		},
	}
	resp.SetBody("data: x\n\ndata: y\n\n")
	require.Len(t, resp.StreamBody, 2)
	assert.Equal(t, "x", resp.StreamBody[0].Data[0].Value)
	assert.Equal(t, "y", resp.StreamBody[1].Data[0].Value)
	assert.True(t, resp.StreamBody[0].TS.Equal(time.Unix(2, 0).UTC()))
	assert.True(t, resp.StreamBody[1].TS.Equal(time.Unix(3, 0).UTC()))
	assert.Equal(t, "data:x\n\ndata:y\n\n", resp.Body)

	out, err := yamlLib.Marshal(resp)
	require.NoError(t, err)
	var back HTTPResp
	require.NoError(t, yamlLib.Unmarshal(out, &back))
	require.Len(t, back.StreamBody, 2)
	assert.Equal(t, "x", back.StreamBody[0].Data[0].Value)
	assert.Equal(t, "y", back.StreamBody[1].Data[0].Value)
}

// VisitBody edits each frame field value, keeping keys, times and boundaries,
// and derives Body again. An unframed response edits Body.
func TestVisitBodyEditsTheSource(t *testing.T) {
	resp := HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "text/event-stream"},
		Body:       "stale",
		StreamBody: []HTTPStreamChunk{
			{TS: time.Unix(2, 0).UTC(), Data: []HTTPStreamDataField{{Key: "event", Value: "tick"}, {Key: "data", Value: "enc:tok"}}},
		},
	}
	resp.VisitBody(func(s string) string { return strings.ReplaceAll(s, "tok", "plain") })
	require.Len(t, resp.StreamBody, 1)
	assert.Equal(t, "event", resp.StreamBody[0].Data[0].Key)
	assert.Equal(t, "tick", resp.StreamBody[0].Data[0].Value)
	assert.Equal(t, "enc:plain", resp.StreamBody[0].Data[1].Value)
	assert.Equal(t, "event:tick\ndata:enc:plain\n\n", resp.Body)

	plain := HTTPResp{Body: "enc:tok"}
	plain.VisitBody(func(s string) string { return strings.ReplaceAll(s, "tok", "plain") })
	assert.Equal(t, "enc:plain", plain.Body)
	assert.Empty(t, plain.StreamBody)
}

// TransformBody edits the whole flat body and reframes it from the new text.
func TestTransformBodyEditsWholeFlatBody(t *testing.T) {
	resp := framesOnlyResp()
	resp.TransformBody(func(body string) string { return strings.ReplaceAll(body, `"n":2`, `"n":20`) })
	require.Len(t, resp.StreamBody, 2)
	assert.Equal(t, `{"n":20}`, resp.StreamBody[1].Data[0].Value)
	assert.Equal(t, "{\"n\":1}\n{\"n\":20}", resp.Body)
}

func TestCloneOwnsItsFrames(t *testing.T) {
	resp := framesOnlyResp()
	c := resp.Clone()
	require.NotSame(t, &resp, c)
	c.VisitBody(func(string) string { return "changed" })
	assert.Equal(t, `{"n":1}`, resp.StreamBody[0].Data[0].Value)
	assert.Equal(t, "changed", c.StreamBody[0].Data[0].Value)
}

// yamlRoundTrip is resp as a recording stores it and reads it back: with the
// flat body derived from its frames, and a cache of that derivation.
func yamlRoundTrip(t *testing.T, resp HTTPResp) HTTPResp {
	t.Helper()
	out, err := yamlLib.Marshal(resp)
	require.NoError(t, err)
	var back HTTPResp
	require.NoError(t, yamlLib.Unmarshal(out, &back))
	return back
}

// Repeated reads of a streamed response's body return the one derivation,
// shared by every copy of it, instead of building it again.
func TestBodyTextDerivesOnceAndSharesIt(t *testing.T) {
	resp := yamlRoundTrip(t, framesOnlyResp())
	require.NotNil(t, resp.bodyCache)
	first := resp.bodyCache.derived.Load()
	require.NotNil(t, first, "the decode kept no cache of the body it derived")

	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
	assert.Same(t, first, resp.bodyCache.derived.Load(), "the read derived the body again")
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())

	copied := resp
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", copied.BodyText())
	assert.Same(t, first, copied.bodyCache.derived.Load(), "a copy did not share the derivation")
}

// A literal response has no cache to fill: BodyText is a value receiver, so it
// cannot install one on the caller's copy. It still reads the frames.
func TestBodyTextOfALiteralResponse(t *testing.T) {
	resp := framesOnlyResp()
	assert.Nil(t, resp.bodyCache)
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
	assert.Nil(t, resp.bodyCache)
}

// A mutation of the body's source gives the mutated response a cache of its
// own: the entry it held is left to the copies that still hold the old frames,
// and the next read derives the new body.
func TestBodyMutationReplacesTheCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*HTTPResp)
		want   string
	}{
		{"SetBody", func(h *HTTPResp) { h.SetBody(`{"n":3}`) }, `{"n":3}`},
		{"TransformBody", func(h *HTTPResp) {
			h.TransformBody(func(s string) string { return strings.ReplaceAll(s, `"n":2`, `"n":20`) })
		}, "{\"n\":1}\n{\"n\":20}"},
		{"VisitBody", func(h *HTTPResp) {
			h.VisitBody(func(s string) string { return strings.ReplaceAll(s, `"n":2`, `"n":21`) })
		}, "{\"n\":1}\n{\"n\":21}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := yamlRoundTrip(t, framesOnlyResp())
			before := resp
			oldCache := resp.bodyCache
			oldEntry := oldCache.derived.Load()
			require.NotNil(t, oldEntry)

			tc.mutate(&resp)
			assert.NotSame(t, oldCache, resp.bodyCache)
			assert.Equal(t, tc.want, resp.BodyText())

			// The copy taken before the mutation still holds the old frames,
			// and the entry derived from them.
			assert.Equal(t, "{\"n\":1}\n{\"n\":2}", before.BodyText())
			assert.Same(t, oldEntry, before.bodyCache.derived.Load())
		})
	}
}

// SyncBody re-derives the flat body from the frames as they are now: a body
// set by hand is replaced, and the cache holds the frames' body again.
func TestSyncBodyDerivesTheFramesAsTheyAre(t *testing.T) {
	resp := yamlRoundTrip(t, framesOnlyResp())
	resp.Body = "stale"
	resp.SyncBody()
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.Body)
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
}

// Frames replaced outside the body methods are still caught: a derivation
// says what it read, and a body of another length is derived again.
func TestBodyTextNoticesAppendedFrames(t *testing.T) {
	resp := yamlRoundTrip(t, framesOnlyResp())
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
	resp.StreamBody = append(resp.StreamBody, HTTPStreamChunk{Data: []HTTPStreamDataField{{Key: "raw", Value: `{"n":3}`}}})
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}\n{\"n\":3}", resp.BodyText())
}

func TestCloneOwnsItsBodyCache(t *testing.T) {
	resp := yamlRoundTrip(t, framesOnlyResp())
	c := resp.Clone()
	require.NotNil(t, c.bodyCache)
	assert.NotSame(t, resp.bodyCache, c.bodyCache)
	c.SetBody(`{"n":9}`)
	assert.Equal(t, "{\"n\":1}\n{\"n\":2}", resp.BodyText())
	assert.Equal(t, `{"n":9}`, c.BodyText())
}
