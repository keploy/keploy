package http

import (
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// maxReportedBytes is the largest protobuf body, a side, compared only to
// report what differs. Reading one takes seconds a megabyte, so a larger one is
// left uncompared, as every such body was, unless the test case fails on it.
const maxReportedBytes = 128 << 10

// maxTextBytes is the longest text a body has: a small message nested deep is
// written many times its size.
const maxTextBytes = 1 << 20

// compareProtobuf compares two bodies that differ and are both one protobuf
// message, by their Content-Type and by their bytes; ok is false for any
// others, which are compared as every other body is. The bytes alone never say
// it: other data reads as protobuf by chance. asserted says the test case
// fails on a difference.
//
// damaged says the recorded body lost bytes when it was recorded
// (keploy/enterprise#4502), so there is nothing to compare the answer with.
func compareProtobuf(recorded, live *models.HTTPResp, bodyNoise map[string][]string, ignoreOrdering, asserted bool) (c protobuf.Comparison, damaged, ok bool) {
	if recorded.Body == live.Body || recorded.Body == "" || live.Body == "" ||
		!carriesProtobuf(recorded.Header) || !carriesProtobuf(live.Header) ||
		!asserted && max(len(recorded.Body), len(live.Body)) > maxReportedBytes {
		return c, false, false
	}
	act, ok := protobuf.Decode(live.Body)
	if !ok {
		return c, false, false
	}
	exp, ok := protobuf.Decode(recorded.Body)
	if lostBytes(recorded.Body, exp, ok) {
		return c, true, true
	}
	if !ok {
		return c, false, false
	}
	return protobuf.Compare(exp, act, bodyNoise, ignoreOrdering, protobuf.Order{}), false, true
}

// ProtobufText is a test's protobuf bodies as text, nil when none has one: a
// message's fields by number, and a repeated field's elements in the order they
// were sent, as a report shows a JSON body's. So the two responses' texts
// differ in what the comparison ignores too.
func ProtobufText(req *models.HTTPReq, recorded, live *models.HTTPResp) *models.ProtobufText {
	t := models.ProtobufText{Request: protobufBody(req.Header, requestBody(req)), Expected: protobufBody(recorded.Header, recorded.Body)}
	if live.Body == recorded.Body && t.Expected != "" && carriesProtobuf(live.Header) {
		t.Actual = t.Expected // most answers: read once
	} else {
		t.Actual = protobufBody(live.Header, live.Body)
	}
	if t == (models.ProtobufText{}) {
		return nil
	}
	return &t
}

// protobufBody is a body as text when its headers and its bytes say it is one
// protobuf message, whole and not too large to show, else "".
func protobufBody(header map[string]string, body string) string {
	if len(body) > maxReportedBytes || !carriesProtobuf(header) {
		return ""
	}
	text, ok := protobuf.Decode(body)
	if !ok || len(text) > maxTextBytes || lostBytes(body, text, ok) {
		return ""
	}
	return protobuf.Indent(protobuf.CanonicalizeKeepingRepeatedOrder(text))
}

// requestBody is a request's body with its Content-Encoding taken off: one kept
// as its bytes is kept as it was sent.
func requestBody(req *models.HTTPReq) string {
	if !req.BodyUndecoded || !carriesProtobuf(req.Header) {
		return req.EffectiveBody()
	}
	body, err := pkg.DecompressQuiet(zap.NewNop(), pkg.ContentEncoding(req.Header), req.EffectiveBodyBytes(), maxReportedBytes)
	if err != nil {
		return ""
	}
	return string(body)
}

// carriesProtobuf reports whether a message's headers say its body is one
// protobuf message, in an encoding keploy takes off before it is compared.
func carriesProtobuf(header map[string]string) bool {
	isProtobuf := false
	for k, v := range header {
		switch strings.ToLower(k) {
		case "content-type":
			isProtobuf = protobuf.IsMediaType(v)
		case "content-encoding":
			if !pkg.IsSupportedContentEncoding(v) {
				return false
			}
		}
	}
	return isProtobuf
}

// lostBytes reports whether a recorded protobuf body went through a JSON
// string, which writes U+FFFD in place of each byte that is not UTF-8. text is
// the body decoded, when it decodes.
func lostBytes(recorded, text string, decodes bool) bool {
	const lost = string(utf8.RuneError)
	if !utf8.ValidString(recorded) || !strings.Contains(recorded, lost) {
		return false
	}
	// An app may answer U+FFFD in a text field of its own. One anywhere else
	// (a tag, a length, a number) is a byte that was lost.
	if !decodes {
		return true
	}
	fields, _ := protobuf.Fields(text)
	inText := 0
	for _, f := range fields {
		if f.Kind == protobuf.KindBytes && utf8.ValidString(f.Value) {
			inText += strings.Count(f.Value, lost)
		}
	}
	return inText < strings.Count(recorded, lost)
}
