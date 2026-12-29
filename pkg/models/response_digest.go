package models

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"hash"
)

// spilledResp holds the lazy loader and pre-computed response body metadata
// for a mock whose response payload was elided/spilled to disk. Instances are
// immutable once installed on a Mock so ShallowCopy/DeepCopy can share the
// pointer safely without races, while keeping Mock within its 640-byte size
// class (replacing the 8-byte hydrator func field with an 8-byte pointer).
type spilledResp struct {
	hydrate func() (SpilledResponse, error)
	bytes   int64
	digest  [32]byte
	hasMeta bool
}

// SetSpilled installs the lazy response hydrator together with the
// pre-computed recorded response body byte length and SHA-256 digest in a
// single immutable spilledResp allocation.
func (m *Mock) SetSpilled(fn func() (*HTTPResp, []MongoResponse, error), size int64, digest [32]byte) {
	if fn == nil {
		m.SetSpilledPayload(nil, size, digest)
		return
	}
	m.SetSpilledPayload(func() (SpilledResponse, error) {
		httpResp, mongoResp, err := fn()
		if err != nil {
			return SpilledResponse{}, err
		}
		return SpilledResponse{HTTP: httpResp, Mongo: mongoResp}, nil
	}, size, digest)
}

// SetSpilledPayload installs a protocol-general lazy response hydrator
// together with pre-computed recorded response byte length and SHA-256 digest
// in a single immutable spilledResp allocation.
func (m *Mock) SetSpilledPayload(fn func() (SpilledResponse, error), size int64, digest [32]byte) {
	if m == nil {
		return
	}
	m.spilled = &spilledResp{
		hydrate: fn,
		bytes:   size,
		digest:  digest,
		hasMeta: true,
	}
}

// SetResponseDigest records the recorded response body byte length and SHA-256
// digest before the response is elided/spilled to disk, so serve-time logging
// reports exact bytes and digest without re-reading the spilled blob.
func (m *Mock) SetResponseDigest(size int64, digest [32]byte) {
	if m == nil {
		return
	}
	next := &spilledResp{
		bytes:   size,
		digest:  digest,
		hasMeta: true,
	}
	if m.spilled != nil {
		next.hydrate = m.spilled.hydrate
	}
	m.spilled = next
}

// ResponseDigest returns the pre-computed recorded response body byte length
// and SHA-256 digest attached before disk spill, if present, without hydrating
// or hashing on the serve path. Pre-computed metadata survives HydrateResponse.
func (m *Mock) ResponseDigest() (int64, [32]byte, bool) {
	if m == nil || m.spilled == nil || !m.spilled.hasMeta {
		return 0, [32]byte{}, false
	}
	return m.spilled.bytes, m.spilled.digest, true
}

// RecordedResponseBytes returns the recorded response body byte length of m
// without computing a digest, hydrating from disk, or performing JSON/base64
// allocations. Returns (0, false) when the byte length cannot be cheaply
// determined without encoding structured messages (e.g. resident Mongo/MySQL
// Message or Postgres packets).
func RecordedResponseBytes(m *Mock) (int64, bool) {
	if m == nil {
		return 0, false
	}
	if m.spilled != nil && m.spilled.hasMeta {
		return m.spilled.bytes, true
	}
	switch {
	case m.Spec.HTTPResp != nil:
		return int64(len(m.Spec.HTTPResp.Body)), true
	case m.Spec.HTTP2Resp != nil:
		return int64(len(m.Spec.HTTP2Resp.Body)), true
	case m.Spec.GRPCResp != nil:
		n := int64(len(m.Spec.GRPCResp.Body.DecodedData))
		for i := range m.Spec.GRPCResp.AdditionalMessages {
			n += int64(len(m.Spec.GRPCResp.AdditionalMessages[i].DecodedData))
		}
		return n, true
	case len(m.Spec.GenericResponses) > 0:
		var n int64
		for i := range m.Spec.GenericResponses {
			for j := range m.Spec.GenericResponses[i].Message {
				msg := &m.Spec.GenericResponses[i].Message[j]
				if msg.Type == String {
					n += int64(len(msg.Data))
				} else {
					n += base64DecodedLen(msg.Data)
				}
			}
		}
		return n, true
	case m.Spec.DNSResp != nil:
		var n int64
		for _, ans := range m.Spec.DNSResp.Answers {
			n += int64(len(ans))
		}
		return n, true
	case len(m.Spec.MySQLResponses) > 0:
		var n int64
		for i := range m.Spec.MySQLResponses {
			if m.Spec.MySQLResponses[i].Payload != "" {
				n += int64(len(m.Spec.MySQLResponses[i].Payload))
			} else if m.Spec.MySQLResponses[i].Message != nil {
				return 0, false
			}
		}
		return n, true
	case len(m.Spec.PostgresResponsesV2) > 0:
		var n int64
		for i := range m.Spec.PostgresResponsesV2 {
			if m.Spec.PostgresResponsesV2[i].Payload != "" {
				n += int64(len(m.Spec.PostgresResponsesV2[i].Payload))
			} else if len(m.Spec.PostgresResponsesV2[i].Packets) > 0 {
				return 0, false
			}
		}
		return n, true
	case len(m.Spec.MongoResponses) > 0, m.Spec.PostgresV3 != nil:
		return 0, false
	default:
		return 0, true
	}
}

// base64DecodedLen returns the exact decoded byte length for a standard base64
// string without allocating, falling back to len(s) when s is not valid
// standard-padded base64.
func base64DecodedLen(s string) int64 {
	if len(s) == 0 || len(s)%4 != 0 {
		return int64(len(s))
	}
	n := (len(s) / 4) * 3
	if s[len(s)-1] == '=' {
		n--
		if s[len(s)-2] == '=' {
			n--
		}
	}
	return int64(n)
}

// ResponsePayloadDigest computes the recorded response body byte length and
// SHA-256 digest of m without mutating m or exposing plaintext.
//
// For mocks carrying pre-computed metadata (attached via SetSpilled or
// SetResponseDigest, including after HydrateResponse), it returns the
// pre-computed values without invoking the hydrator or re-hashing.
func ResponsePayloadDigest(m *Mock) (int64, [32]byte) {
	if m == nil {
		return 0, sha256.Sum256(nil)
	}
	if m.spilled != nil && m.spilled.hasMeta {
		return m.spilled.bytes, m.spilled.digest
	}

	h := sha256.New()
	var n int64
	writeString := func(s string) {
		if len(s) == 0 {
			return
		}
		var buf [32 * 1024]byte
		for off := 0; off < len(s); {
			copied := copy(buf[:], s[off:])
			_, _ = h.Write(buf[:copied])
			off += copied
		}
		n += int64(len(s))
	}
	writeBytes := func(b []byte) {
		if len(b) == 0 {
			return
		}
		_, _ = h.Write(b)
		n += int64(len(b))
	}

	writeJSON := func(v any) {
		// Encode JSON directly into the SHA-256 hasher via json.Encoder and
		// strip its single trailing newline so the digest and byte count stay
		// byte-for-byte identical to json.Marshal (including nil -> "null")
		// without allocating a separate []byte copy at the call site.
		tw := &trimTrailingNewlineHashWriter{h: h}
		if err := json.NewEncoder(tw).Encode(v); err == nil {
			tw.flush(true)
			n += tw.written
		}
	}

	switch {
	case m.Spec.HTTPResp != nil:
		writeString(m.Spec.HTTPResp.Body)
	case m.Spec.HTTP2Resp != nil:
		writeString(m.Spec.HTTP2Resp.Body)
	case m.Spec.GRPCResp != nil:
		for _, msg := range m.Spec.GRPCResp.AllMessages() {
			writeString(msg.DecodedData)
		}
	case len(m.Spec.GenericResponses) > 0:
		for _, resp := range m.Spec.GenericResponses {
			for _, msg := range resp.Message {
				if msg.Type == String {
					writeString(msg.Data)
				} else if decoded, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
					writeBytes(decoded)
				} else {
					writeString(msg.Data)
				}
			}
		}
	case m.Spec.DNSResp != nil:
		for _, ans := range m.Spec.DNSResp.Answers {
			writeString(ans)
		}
	case len(m.Spec.MongoResponses) > 0:
		for _, resp := range m.Spec.MongoResponses {
			writeJSON(resp.Message)
		}
	case len(m.Spec.MySQLResponses) > 0:
		for _, resp := range m.Spec.MySQLResponses {
			if resp.Payload != "" {
				writeString(resp.Payload)
			} else if resp.Message != nil {
				writeJSON(resp.Message)
			}
		}
	case len(m.Spec.PostgresResponsesV2) > 0:
		for _, resp := range m.Spec.PostgresResponsesV2 {
			if resp.Payload != "" {
				writeString(resp.Payload)
			} else if len(resp.Packets) > 0 {
				writeJSON(resp.Packets)
			}
		}
	case m.Spec.PostgresV3 != nil:
		writeJSON(m.Spec.PostgresV3)
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return n, sum
}

// trimTrailingNewlineHashWriter streams bytes written by json.Encoder into a
// hash.Hash while holding back a trailing '\n' so flush(true) drops the single
// newline json.Encoder.Encode appends, matching json.Marshal byte-for-byte.
type trimTrailingNewlineHashWriter struct {
	h         hash.Hash
	written   int64
	pendingNL bool
}

func (w *trimTrailingNewlineHashWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.pendingNL {
		_, _ = w.h.Write([]byte{'\n'})
		w.written++
		w.pendingNL = false
	}
	if p[len(p)-1] == '\n' {
		w.pendingNL = true
		if len(p) > 1 {
			_, _ = w.h.Write(p[:len(p)-1])
			w.written += int64(len(p) - 1)
		}
		return len(p), nil
	}
	_, _ = w.h.Write(p)
	w.written += int64(len(p))
	return len(p), nil
}

func (w *trimTrailingNewlineHashWriter) flush(dropTrailingNL bool) {
	if w.pendingNL && !dropTrailingNL {
		_, _ = w.h.Write([]byte{'\n'})
		w.written++
	}
	w.pendingNL = false
}
