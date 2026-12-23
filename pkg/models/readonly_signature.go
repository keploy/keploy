package models

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ReadOnlyCallSignature returns a canonical deterministic signature covering
// BOTH request AND recorded response for m ONLY when IsReadOnlyDataMock(m) is
// true (strict fail-closed read-only check). Returns ("", false) for any
// write, mutating/unsure read, spilled/missing response, fault, or
// unclassified protocol. Including the response digest guarantees that an
// in-window test call with the same request as a background call but a
// DIFFERENT recorded answer never shares a signature with the background call.
func ReadOnlyCallSignature(m *Mock) (string, bool) {
	if m == nil {
		return "", false
	}
	if m.onDisk != nil {
		if !m.onDisk.readOnlyData || m.onDisk.readOnlyCallSig == "" {
			return "", false
		}
		return m.onDisk.readOnlyCallSig, true
	}
	if !IsReadOnlyDataMock(m) {
		return "", false
	}
	if m.HasSpilledResponse() {
		return "", false
	}
	switch m.Kind {
	case HTTP, MySQL, Mongo:
		reqKey, ok := ReadThroughKey(m)
		if !ok || reqKey == "" {
			return "", false
		}
		respDigest := ReadThroughResponseDigest(m)
		if respDigest == "" {
			return "", false
		}
		return hashReadThroughParts(string(m.Kind), reqKey, respDigest), true
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return "", false
		}
		var ct, ce string
		for k, v := range m.Spec.HTTP2Resp.Headers {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "content-type":
				ct = strings.TrimSpace(v)
			case "content-encoding":
				ce = strings.TrimSpace(v)
			}
		}
		return hashReadThroughParts(
			string(HTTP2),
			strings.ToUpper(strings.TrimSpace(string(m.Spec.HTTP2Req.Method))),
			strings.ToLower(strings.TrimSpace(m.Spec.HTTP2Req.Scheme)),
			strings.ToLower(strings.TrimSpace(m.Spec.HTTP2Req.Authority)),
			strings.TrimSpace(m.Spec.HTTP2Req.URL),
			fmt.Sprintf("%d", m.Spec.HTTP2Resp.StatusCode),
			ct,
			ce,
			m.Spec.HTTP2Resp.Body,
		), true
	case PostgresV3:
		if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil || m.Spec.PostgresV3.Query.Response == nil {
			return "", false
		}
		if m.Spec.PostgresV3.Query.Response.Error != nil || m.Spec.PostgresV3.Query.SideEffects != nil {
			return "", false
		}
		port := readThroughDestPort(m.Spec.Metadata)
		parts := []string{
			string(PostgresV3),
			port,
			strings.TrimSpace(m.Spec.PostgresV3.Query.SQLNormalized),
		}
		for _, oid := range m.Spec.PostgresV3.Query.ParamOIDs {
			parts = append(parts, fmt.Sprintf("oid:%d", oid))
		}
		for _, bv := range m.Spec.PostgresV3.Query.BindValues {
			parts = append(parts, fmt.Sprintf("v:%v", bv.Value))
		}
		for _, lit := range m.Spec.PostgresV3.Query.Literals {
			parts = append(parts, fmt.Sprintf("lit:%v", lit.Value))
		}
		respBytes, err := json.Marshal(m.Spec.PostgresV3.Query.Response)
		if err != nil || len(respBytes) == 0 {
			return "", false
		}
		parts = append(parts, "resp:"+string(respBytes))
		return hashReadThroughParts(parts...), true
	case REDIS:
		if len(m.Spec.GenericResponses) == 0 {
			return "", false
		}
		port := readThroughDestPort(m.Spec.Metadata)
		parts := []string{string(REDIS), port}
		for _, req := range m.Spec.GenericRequests {
			for _, msg := range req.Message {
				parts = append(parts, "req:"+decodeGenericMessage(msg))
			}
		}
		for _, resp := range m.Spec.GenericResponses {
			for _, msg := range resp.Message {
				parts = append(parts, "resp:"+decodeGenericMessage(msg))
			}
		}
		return hashReadThroughParts(parts...), true
	default:
		return "", false
	}
}
