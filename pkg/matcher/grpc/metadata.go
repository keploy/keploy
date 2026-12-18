package grpc

import (
	"encoding/base64"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// Response metadata (ordinary headers and trailers) is compared as an HTTP
// response's headers are: every header the recording carries must come back
// with the same value, and none may be added. A gRPC answer carries some
// headers that are not the service's to set, and those are left out:
//
//   - the ones the gRPC library reads off the wire itself and never hands
//     its caller (grpc-go's isReservedHeader), so keploy's replay client
//     cannot see them: grpc-encoding, grpc-message-type, grpc-timeout, te.
//     content-type is compared on its own (it decides whether the body is
//     protobuf at all), and grpc-status and grpc-message are the status,
//     compared on their own too;
//   - user-agent, which grpc-go does hand on, but which names the server's
//     library, not its answer;
//   - grpc-accept-encoding, the compressors the server's library offers,
//     transport negotiation and no part of the answer;
//   - content-length, which gRPC does not use, but a proxy in front of the
//     service may add.
var skippedMetadata = map[string]bool{
	"content-type":         true,
	"grpc-status":          true,
	"grpc-message":         true,
	"grpc-encoding":        true,
	"grpc-accept-encoding": true,
	"grpc-message-type":    true,
	"grpc-timeout":         true,
	"te":                   true,
	"user-agent":           true,
	"content-length":       true,
}

// metadataDiffKey is the differences key of one metadata entry: a header's
// as the :status and content-type ones are keyed, a trailer's under
// "trailers.", where the grpc-status difference is keyed.
func metadataDiffKey(trailer bool, name string) string {
	if trailer {
		return "trailers." + name
	}
	return "headers.ordinary_headers." + name
}

// isMetadataDiffKey reports whether a differences key is one compareMetadata
// made: an ordinary header other than content-type, or a trailer other than
// grpc-status.
func isMetadataDiffKey(key string) bool {
	if name, ok := strings.CutPrefix(key, "headers.ordinary_headers."); ok {
		return name != "content-type"
	}
	if name, ok := strings.CutPrefix(key, "trailers."); ok {
		return name != "grpc-status"
	}
	return false
}

// compareMetadata compares one side's metadata (the ordinary headers, or the
// trailers) and records each entry in rows, one HeaderResult per name, the
// differing ones in differences under metadataDiffKey. rowAt maps each
// differences key to its row, so noise that excuses one marks it matched.
func compareMetadata(trailer bool, expected, actual map[string]string, differences map[string]grpcDiff, rows *[]models.HeaderResult, rowAt map[string]int) {
	names := map[string]bool{}
	for k := range expected {
		names[strings.ToLower(k)] = true
	}
	for k := range actual {
		names[strings.ToLower(k)] = true
	}
	sorted := make([]string, 0, len(names))
	for k := range names {
		if !skippedMetadata[k] {
			sorted = append(sorted, k)
		}
	}
	sort.Strings(sorted)

	for _, name := range sorted {
		exp, inExp := lookupFold(expected, name)
		act, inAct := lookupFold(actual, name)
		if strings.HasSuffix(name, "-bin") {
			// Shown, and compared, in one form: each value as unpadded
			// base64, which the wire may pad or not.
			exp, act = binShown(exp), binShown(act)
		}
		row := models.HeaderResult{
			Normal:   inExp && inAct && sameMetadataValue(exp, act),
			Expected: models.Header{Key: name},
			Actual:   models.Header{Key: name},
		}
		// A side that lacks the header has a nil Value, as CompareHeaders
		// reports it for an HTTP answer, so a reader (and the volatile-header
		// rule) can tell "absent" from "empty".
		if inExp {
			row.Expected.Value = []string{exp}
		}
		if inAct {
			row.Actual.Value = []string{act}
		}
		key := metadataDiffKey(trailer, name)
		if !row.Normal {
			d := grpcDiff{Expected: exp, Actual: act, missing: inExp && !inAct}
			switch {
			case !inAct:
				d.Message = "missing " + metadataKind(trailer) + " in response"
			case !inExp:
				d.Message = "unexpected " + metadataKind(trailer) + " in response"
			default:
				d.Message = metadataKind(trailer) + " value mismatch"
			}
			differences[key] = d
		}
		rowAt[key] = len(*rows)
		*rows = append(*rows, row)
	}
}

// compareStatusMessage compares the grpc-message trailer: the status message
// the service sent with its grpc-status. The recording holds it as it came
// over the wire, percent-encoded (the gRPC spec's "Status-Message"); the
// replayed answer holds it as grpc-go decoded it. An answer with no message
// and one with an empty message are the same answer.
//
// Only an error's message is compared: grpc-go hands its caller the message
// of a call that ended in error alone (an OK call's RecvMsg ends on io.EOF),
// so the message a server sends with OK is one keploy's replay never sees.
func compareStatusMessage(expected, actual map[string]string, differences map[string]grpcDiff, rows *[]models.HeaderResult, rowAt map[string]int) {
	if code, _ := lookupFold(expected, "grpc-status"); parseGrpcStatus(code) == 0 {
		return
	}
	exp, _ := lookupFold(expected, "grpc-message")
	act, _ := lookupFold(actual, "grpc-message")
	exp = decodeGrpcMessage(exp)
	if exp == "" && act == "" {
		return
	}
	row := models.HeaderResult{
		Normal:   exp == act,
		Expected: models.Header{Key: "grpc-message", Value: []string{exp}},
		Actual:   models.Header{Key: "grpc-message", Value: []string{act}},
	}
	key := metadataDiffKey(true, "grpc-message")
	if !row.Normal {
		differences[key] = grpcDiff{Expected: exp, Actual: act, Message: "grpc-message mismatch"}
	}
	rowAt[key] = len(*rows)
	*rows = append(*rows, row)
}

func metadataKind(trailer bool) string {
	if trailer {
		return "trailer"
	}
	return "header"
}

// lookupFold reads a header by name, case-insensitively: HTTP/2 sends them
// lowercase, but a recording edited by hand may not.
func lookupFold(m map[string]string, name string) (string, bool) {
	if v, ok := m[name]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

// sameMetadataValue compares two values of one header, as a client reads
// them: several values of one name joined with ", " in the order sent.
//
// A recording keploy made before it kept every value (pkg.ProcessHeaders)
// holds the last value of a name sent more than once; an answer whose last
// value is the recorded one is the answer that recording was made of.
func sameMetadataValue(expected, actual string) bool {
	if expected == actual {
		return true
	}
	i := strings.LastIndex(actual, ", ")
	return i >= 0 && actual[i+2:] == expected
}

// binShown is a "-bin" header's value in the one form both sides are shown
// and compared in: each of its values as unpadded base64. A recording holds
// the wire's base64, padded or not (or raw C-core NUL-prefixed true-binary
// bytes from an older local YAML recording); keploy's replay client holds
// unpadded base64 (pkg.metadataValue): base64 holds no ", ", so the values
// split back apart.
func binShown(v string) string {
	if v == "" {
		return v
	}
	if strings.HasPrefix(v, "\x00") {
		parts := strings.Split(v[1:], ", \x00")
		for i, p := range parts {
			parts[i] = base64.RawStdEncoding.EncodeToString([]byte(p))
		}
		return strings.Join(parts, ", ")
	}
	parts := strings.Split(v, ", ")
	for i, p := range parts {
		parts[i] = base64.RawStdEncoding.EncodeToString(decodeBin(p))
	}
	return strings.Join(parts, ", ")
}

func decodeBin(v string) []byte {
	if b, err := base64.RawStdEncoding.DecodeString(v); err == nil {
		return b
	}
	if b, err := base64.StdEncoding.DecodeString(v); err == nil {
		return b
	}
	return []byte(v)
}

// AsClientReads is a recorded trailer (or Trailers-Only header) block as a
// gRPC client reads it, the form keploy's replay client holds an answer's
// in: grpc-message percent-decoded, a "-bin" value as unpadded base64
// (pkg.metadataValue).
// The replay stands a recording's trailers in for the ones an app never sent
// (a stream it held open, an answer judged on its start): read as the wire
// holds them, they differed from themselves.
func AsClientReads(h models.GrpcHeaders) models.GrpcHeaders {
	out := models.GrpcHeaders{PseudoHeaders: map[string]string{}, OrdinaryHeaders: map[string]string{}}
	for k, v := range h.PseudoHeaders {
		out.PseudoHeaders[k] = v
	}
	for k, v := range h.OrdinaryHeaders {
		switch {
		case strings.EqualFold(k, "grpc-message"):
			v = decodeGrpcMessage(v)
		case strings.HasSuffix(strings.ToLower(k), "-bin"):
			v = binShown(v)
		}
		out.OrdinaryHeaders[k] = v
	}
	return out
}

// decodeGrpcMessage undoes the gRPC spec's percent-encoding of grpc-message
// ("%" followed by two hex digits; every other byte is itself). A malformed
// escape is kept as it is, as grpc-go keeps it.
func decodeGrpcMessage(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, ok := unhex(s[i+1]); ok {
				if lo, ok := unhex(s[i+2]); ok {
					b.WriteByte(hi<<4 | lo)
					i += 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
