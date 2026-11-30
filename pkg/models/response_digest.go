package models

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
)

// spilledResp holds the lazy loader and pre-computed response body metadata
// for a mock whose response payload was elided/spilled to disk. Instances are
// immutable once installed on a Mock so ShallowCopy/DeepCopy can share the
// pointer safely without races, while keeping Mock within its 640-byte size
// class (replacing the 8-byte hydrator func field with an 8-byte pointer).
type spilledResp struct {
	hydrate func() (*HTTPResp, []MongoResponse, error)
	bytes   int64
	digest  [32]byte
	hasMeta bool
}

// SetResponseDigest records the served response body byte length and SHA-256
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

// ResponsePayloadDigest computes the served response body byte length and
// SHA-256 digest of m without mutating m or exposing plaintext.
//
// For mocks whose response is currently elided/spilled to disk, it returns the
// pre-computed metadata attached via SetResponseDigest without invoking the
// hydrator.
func ResponsePayloadDigest(m *Mock) (int64, [32]byte) {
	if m == nil {
		return 0, sha256.Sum256(nil)
	}
	if m.spilled != nil && m.spilled.hasMeta && m.HasSpilledResponse() {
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
			if b, err := json.Marshal(resp.Message); err == nil {
				writeBytes(b)
			}
		}
	case len(m.Spec.MySQLResponses) > 0:
		for _, resp := range m.Spec.MySQLResponses {
			if resp.Payload != "" {
				writeString(resp.Payload)
			} else if resp.Message != nil {
				if b, err := json.Marshal(resp.Message); err == nil {
					writeBytes(b)
				}
			}
		}
	case len(m.Spec.PostgresResponsesV2) > 0:
		for _, resp := range m.Spec.PostgresResponsesV2 {
			if resp.Payload != "" {
				writeString(resp.Payload)
			} else if len(resp.Packets) > 0 {
				if b, err := json.Marshal(resp.Packets); err == nil {
					writeBytes(b)
				}
			}
		}
	case m.Spec.PostgresV3 != nil:
		if b, err := json.Marshal(m.Spec.PostgresV3); err == nil {
			writeBytes(b)
		}
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return n, sum
}
