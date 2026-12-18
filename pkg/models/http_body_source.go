package models

import "time"

// A response's body has one source: its stream frames (StreamBody) when it
// has them, since only they keep each piece's time and boundaries, and the
// flat Body string otherwise (a response that is not a stream, or one
// recorded before frames). Body is derived from the frames. Reads should go
// through BodyText (or EffectiveBody), and edits through SetBody, VisitBody or
// TransformBody so both forms stay in step.

// HasFrames reports whether h's body is held as stream frames.
func (h HTTPResp) HasFrames() bool {
	return len(h.StreamBody) > 0
}

// bodyFromFrames reconstructs h.Body from its frames. It returns h.Body when
// h has no frames.
func (h HTTPResp) bodyFromFrames() string {
	if len(h.StreamBody) == 0 {
		return h.Body
	}
	return streamChunksToLegacyBody(h.StreamBody, detectStreamBodyKind(h.Header))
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
		for i := range h.StreamBody {
			for j := range h.StreamBody[i].Data {
				h.StreamBody[i].Data[j].Value = visit(h.StreamBody[i].Data[j].Value)
			}
		}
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
