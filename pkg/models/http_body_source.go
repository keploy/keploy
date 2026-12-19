package models

import (
	"sync/atomic"
	"time"
)

// A response's body has one source: its stream frames (StreamBody) when it
// has them, since only they keep each piece's time and boundaries, and the
// flat Body string otherwise (a response that is not a stream, or one
// recorded before frames). Body is derived from the frames. Reads should go
// through BodyText (or EffectiveBody), and edits through SetBody, VisitBody or
// TransformBody so both forms stay in step.

// respBodyCache is the flat body derived from a response's stream frames. A
// response is copied by value everywhere it goes (a mock's spec holds one, a
// matcher reads a copy), so the cache sits behind a pointer its copies share:
// one derivation serves them all. A copy that mutates its frames gives itself
// a fresh cache (resetBodyCache), so copies still holding the old frames keep
// the body that matches them.
type respBodyCache struct {
	derived atomic.Pointer[derivedBody]
}

// derivedBody is one derivation: the body, and what it was derived from (the
// number of frames and the content type that reads them). They are kept
// together, behind one pointer, so a reader sees a whole entry however many
// copies derive at once.
type derivedBody struct {
	body        string
	contentType string
	frames      int
}

// get is the body derived from h, from c, if c holds one derived from h's
// frames and content type. A nil c holds none.
func (c *respBodyCache) get(h HTTPResp) (string, bool) {
	if c == nil {
		return "", false
	}
	d := c.derived.Load()
	if d == nil || d.frames != len(h.StreamBody) || d.contentType != getHeaderValueCaseInsensitiveModel(h.Header, "Content-Type") {
		return "", false
	}
	return d.body, true
}

// put records body as the derivation of h's frames and content type. A nil c
// records nothing.
func (c *respBodyCache) put(h HTTPResp, body string) {
	if c == nil {
		return
	}
	c.derived.Store(&derivedBody{
		body:        body,
		contentType: getHeaderValueCaseInsensitiveModel(h.Header, "Content-Type"),
		frames:      len(h.StreamBody),
	})
}

// clone is c's own copy: no pointer shared with it.
func (c *respBodyCache) clone() *respBodyCache {
	if c == nil {
		return nil
	}
	out := &respBodyCache{}
	if d := c.derived.Load(); d != nil {
		dd := *d
		out.derived.Store(&dd)
	}
	return out
}

// resetBodyCache gives h a fresh cache when it has one, or frames to cache: a
// copy that still holds the old cache keeps the body derived from the frames
// it holds. Call it after mutating h's frames, before deriving them again.
func (h *HTTPResp) resetBodyCache() {
	if h.bodyCache != nil || len(h.StreamBody) > 0 {
		h.bodyCache = &respBodyCache{}
	}
}

// HasFrames reports whether h's body is held as stream frames.
func (h HTTPResp) HasFrames() bool {
	return len(h.StreamBody) > 0
}

// bodyFromFrames reconstructs h.Body from its frames. It returns h.Body when
// h has no frames. A derivation is cached on the response's shared cache, so
// reading the same response's body again costs a load.
func (h HTTPResp) bodyFromFrames() string {
	if len(h.StreamBody) == 0 {
		return h.Body
	}
	if body, ok := h.bodyCache.get(h); ok {
		return body
	}
	body := streamChunksToLegacyBody(h.StreamBody, detectStreamBodyKind(h.Header))
	h.bodyCache.put(h, body)
	return body
}

// storedBody is the body written outside YAML: h.Body, or the flat form of
// its frames when those are the source. An undecoded body keeps h.Body (its
// bytes are in BodyRaw).
func (h HTTPResp) storedBody() string {
	if h.BodyUndecoded {
		return h.Body
	}
	if len(h.StreamBody) > 0 {
		return h.bodyFromFrames()
	}
	return h.Body
}

// BodyText is the response body as its source holds it: BodyRaw's bytes for
// an undecoded body, the flat form of the frames when h has frames, else
// Body.
func (h HTTPResp) BodyText() string {
	if h.BodyUndecoded {
		return string(h.BodyRaw)
	}
	return h.storedBody()
}

// SyncBody makes Body the flat form of h's frames when h has frames.
func (h *HTTPResp) SyncBody() {
	if h.BodyUndecoded || len(h.StreamBody) == 0 {
		return
	}
	h.resetBodyCache()
	h.Body = h.bodyFromFrames()
}

// SetBody replaces the response's body on its source: when the response has
// frames they are re-split from body (keeping each frame's timestamp where it
// can), else Body is set. An undecoded body's bytes are replaced.
func (h *HTTPResp) SetBody(body string) {
	if h.BodyUndecoded {
		h.BodyRaw = BinaryBytes(body)
		return
	}
	if len(h.StreamBody) == 0 {
		h.Body = body
		return
	}
	h.StreamBody = h.reframeBody(body)
	h.resetBodyCache()
	h.Body = h.bodyFromFrames()
}

// reframeBody splits body into the frames of h's stream, keeping the
// timestamps of the frames h already holds where their positions still exist.
func (h *HTTPResp) reframeBody(body string) []HTTPStreamChunk {
	old := h.StreamBody
	if body == "" {
		return nil
	}
	var ts time.Time
	if len(old) > 0 {
		ts = old[0].TS
	}
	if ts.IsZero() {
		ts = h.Timestamp
	}
	contentType := getHeaderValueCaseInsensitiveModel(h.Header, "Content-Type")
	format := httpStreamFormatOf(contentType)
	var chunks []HTTPStreamChunk
	switch format {
	case HTTPStreamSSE, HTTPStreamNDJSON, HTTPStreamText, HTTPStreamBinary:
		chunks = splitStreamBody(format, body, ts)
	}
	if len(chunks) == 0 {
		switch {
		case detectStreamBodyKind(h.Header) == streamBodyKindSSE:
			chunks = parseSSEBodyToChunks(body, ts)
		case len(old) > 1 && oldFramesAreRaw(old):
			chunks = parseRawBodyToChunks(body, ts, false)
		default:
			chunks = []HTTPStreamChunk{{TS: ts, Data: []HTTPStreamDataField{{Key: "raw", Value: body}}}}
		}
	}
	for i := range chunks {
		switch {
		case i < len(old):
			chunks[i].TS = old[i].TS
		case len(old) > 0:
			chunks[i].TS = old[len(old)-1].TS
		default:
			chunks[i].TS = h.Timestamp
		}
	}
	return chunks
}

// oldFramesAreRaw reports whether every frame holds a single raw field.
func oldFramesAreRaw(chunks []HTTPStreamChunk) bool {
	for _, c := range chunks {
		if len(c.Data) != 1 || c.Data[0].Key != "raw" {
			return false
		}
	}
	return true
}

// VisitBody applies visit to each text piece of the response's body on
// whichever copy is its source: each frame field's value when h has frames,
// else Body (or BodyRaw's bytes for an undecoded body). Frame timestamps and
// boundaries are kept, and Body is derived again from the frames.
func (h *HTTPResp) VisitBody(visit func(string) string) {
	if visit == nil {
		return
	}
	if h.BodyUndecoded {
		h.BodyRaw = BinaryBytes(visit(string(h.BodyRaw)))
		return
	}
	if len(h.StreamBody) > 0 {
		// On a copy of the frames: a copy of h still holds the old ones (and
		// the body derived from them), as after SetBody.
		frames := make([]HTTPStreamChunk, len(h.StreamBody))
		for i, chunk := range h.StreamBody {
			frames[i].TS = chunk.TS
			if len(chunk.Data) == 0 {
				continue
			}
			frames[i].Data = make([]HTTPStreamDataField, len(chunk.Data))
			for j, field := range chunk.Data {
				frames[i].Data[j] = HTTPStreamDataField{Key: field.Key, Value: visit(field.Value)}
			}
		}
		h.StreamBody = frames
		h.resetBodyCache()
		h.Body = h.bodyFromFrames()
		return
	}
	h.Body = visit(h.Body)
}

// TransformBody applies transform to the response's flat body and writes the
// result back to its source (SetBody): frames are split again from the new
// body, keeping timestamps where they can, else Body is set.
func (h *HTTPResp) TransformBody(transform func(string) string) {
	if transform == nil {
		return
	}
	h.SetBody(transform(h.BodyText()))
}

// Clone returns a deep copy of r: its headers, frames and marks are its own.
func (r *HTTPResp) Clone() *HTTPResp {
	return r.clone()
}
