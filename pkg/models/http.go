package models

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	// MetadataBodyUndecoded is stamped on an HTTP mock's Spec.Metadata ("true")
	// when a Content-Encoding body could not be decoded (unsupported encoding,
	// decoder window exceeded, or corrupt stream) and its exact wire bytes were
	// preserved in BodyRaw instead of text.
	MetadataBodyUndecoded = "body_undecoded"
	// MetadataBodyDecodeError names the short cause alongside
	// MetadataBodyUndecoded (e.g. "unsupported_encoding", "window_exceeded",
	// "decode_failed").
	MetadataBodyDecodeError = "body_decode_error"
	// MetadataExpectContinueRefused is stamped on an HTTP mock's Spec.Metadata
	// ("true") when the client sent Expect: 100-continue with a request body
	// (Content-Length > 0 or Transfer-Encoding: chunked) and the server answered
	// with a final response (status >= 200) without sending 100 Continue, so the
	// request body was never transmitted.
	MetadataExpectContinueRefused = "expect_continue_refused"
)

// BinaryBytes holds raw, potentially non-UTF-8 wire bytes on HTTPReq/HTTPResp.
// JSON marshals it as base64 (never substituting U+FFFD), BSON stores it as
// native binary, gob copies raw bytes, and YAML writes a standard ASCII base64
// string scalar so both YAML and yaml.Node->JSON (DocToJSON) round-trip
// identically without yaml.v3 decoding !!binary into non-UTF-8 Go strings.
type BinaryBytes []byte

// MarshalYAML emits BinaryBytes as a standard base64 string scalar.
func (b BinaryBytes) MarshalYAML() (interface{}, error) {
	if len(b) == 0 {
		return nil, nil
	}
	return &yamlLib.Node{
		Kind:  yamlLib.ScalarNode,
		Tag:   "!!str",
		Value: base64.StdEncoding.EncodeToString(b),
	}, nil
}

// UnmarshalYAML reads a YAML !!binary (base64) scalar or byte sequence back
// into exact bytes.
func (b *BinaryBytes) UnmarshalYAML(node *yamlLib.Node) error {
	if node == nil || node.Tag == "!!null" {
		*b = nil
		return nil
	}
	switch node.Kind {
	case yamlLib.ScalarNode:
		if node.Value == "" {
			*b = nil
			return nil
		}
		raw, err := base64.StdEncoding.DecodeString(stripBase64Whitespace(node.Value))
		if err != nil {
			return fmt.Errorf("decode binary body: %w", err)
		}
		*b = raw
		return nil
	case yamlLib.SequenceNode:
		var raw []byte
		if err := node.Decode(&raw); err != nil {
			return err
		}
		*b = raw
		return nil
	default:
		return fmt.Errorf("unexpected YAML node kind %d for binary body", node.Kind)
	}
}

type Method string

// BodyRef stores a reference to a large request body that has been offloaded
// to the assets directory (bodies > 1MB). When BodyRef is set, Body will be empty.
type BodyRef struct {
	Path string `json:"path" yaml:"path"` // relative path to the asset file
	Size int64  `json:"size" yaml:"size"` // original content size in bytes
}

// HeaderLineLengths records, for each header name that arrived on more than one
// wire line, the length in bytes of each line's value, in arrival order.
//
// Header keeps one value per name, the lines joined with "," (RFC 9110 §5.3),
// because matching, noise and templating all work on that form. The join alone
// cannot be undone: `X-A: a` twice and `X-A: a,a` once both store "a,a",
// and a value can carry commas of its own. The lengths say where each line
// ends, so replay sends the lines again (pkg.ToWireHTTPHeader) instead of one
// folded line, which is a different request to an app that reads the first
// value.
//
// Lengths rather than a second copy of the values, so nothing that a secret
// encryptor or obfuscator rewrites in Header survives here in plain text. A
// Header value that no longer fits its lengths (edited, templated, obfuscated)
// is sent as one line, as a recording without lengths always was.
type HeaderLineLengths map[string][]int

type HTTPReq struct {
	Method        Method            `json:"method" yaml:"method"`
	ProtoMajor    int               `json:"proto_major" yaml:"proto_major"` // e.g. 1
	ProtoMinor    int               `json:"proto_minor" yaml:"proto_minor"` // e.g. 0
	URL           string            `json:"url" yaml:"url"`
	URLParams     map[string]string `json:"url_params" yaml:"url_params,omitempty"`
	Header        map[string]string `json:"header" yaml:"header"`
	Body          string            `json:"body" yaml:"body"`
	BodyRaw       BinaryBytes       `json:"body_raw,omitempty" yaml:"body_raw,omitempty"`
	BodyUndecoded bool              `json:"body_undecoded,omitempty" yaml:"body_undecoded,omitempty"`
	BodyRef       BodyRef           `json:"body_ref,omitempty" yaml:"body_ref,omitempty"` // set when body is offloaded to assets (>1MB)
	Binary        string            `json:"binary" yaml:"binary,omitempty"`
	Form          []FormData        `json:"form" yaml:"form,omitempty"`
	Timestamp     time.Time         `json:"timestamp" yaml:"timestamp"`

	// HeaderLineLengths holds the wire lines behind a Header value that arrived
	// on more than one line (see the type). Absent for every other request, so
	// a recording without a repeated header is unchanged.
	HeaderLineLengths HeaderLineLengths `json:"header_line_lengths,omitempty" yaml:"header_line_lengths,omitempty"`

	// RawFormBody marks a recorded request whose exact
	// "application/x-www-form-urlencoded" body was stored raw on the wire
	// (percent-encoded) rather than QueryUnescape'd whole as older builds
	// stored it. Absent (false) on every other request and on legacy
	// recordings, so YAML/JSON/BSON output is unchanged outside new exact-CT
	// form recordings.
	RawFormBody bool `json:"raw_form_body,omitempty" yaml:"raw_form_body,omitempty"`

	// URLRendered marks a URL a replay rendered from its test set's
	// templates (pkg/templates): each value in it is escaped for its place,
	// so it is sent as it stands. Never stored.
	URLRendered bool `json:"-" yaml:"-" bson:"-"`

	// NOTE: schema-noise (req_body_noise) is NOT stored here. It lives on the
	// kind-agnostic MockSpec.ReqBodyNoise for every parser, HTTP included, so the
	// learn/enforce flow is uniform across protocols (see pkg/agent/proxy/
	// integrations/schemanoise).
}

type HTTPSchema struct {
	Metadata         map[string]string             `json:"metadata" yaml:"metadata"`
	Request          HTTPReq                       `json:"req" yaml:"req"`
	Response         HTTPResp                      `json:"resp" yaml:"resp"`
	Objects          []*OutputBinary               `json:"objects" yaml:"objects"`
	Assertions       map[AssertionType]interface{} `json:"assertions" yaml:"assertions,omitempty"`
	Created          int64                         `json:"created" yaml:"created,omitempty"`
	ReqTimestampMock time.Time                     `json:"reqTimestampMock" yaml:"reqTimestampMock,omitempty"`
	ResTimestampMock time.Time                     `json:"resTimestampMock" yaml:"resTimestampMock,omitempty"`
	AppPort          uint16                        `json:"app_port" yaml:"app_port,omitempty"`
	// ClientAddr is TestCase.ClientAddr: the recorded call's client.
	ClientAddr string `json:"client_addr,omitempty" yaml:"client_addr,omitempty"`
	// Fault: how the call ended without its whole answer (see Fault); nil
	// for a call that got one.
	Fault *Fault `json:"fault,omitempty" yaml:"fault,omitempty"`
}

// MarshalYAML writes s as its fields are tagged, with one rule over them: a
// fault that sends the head (Fault.SendsHead) has replay send BodyBytes of the
// body as the upstream sent them, so that body is written as those bytes and
// never as a stream's frames. A stream's frames do not keep its bytes: an SSE
// field's space after its ':' and its line ends are not kept, so the first
// BodyBytes of the body they read back as are not the bytes the client read
// at record. A body already held as frames (read back from them: StreamBody)
// stays frames, never rewritten as the bytes they read back as, and replay
// refuses its fault (faultHead).
func (s HTTPSchema) MarshalYAML() (interface{}, error) {
	type plain HTTPSchema // no MarshalYAML of its own: s's fields as tagged
	if s.Fault != nil && s.Fault.SendsHead() {
		s.Response.bodyOnWire = true // s is a copy: the caller's is untouched
	}
	return plain(s), nil
}

type FormData struct {
	Key       string   `json:"key" bson:"key" yaml:"key"`
	Values    []string `json:"values" bson:"values,omitempty" yaml:"values,omitempty"`
	Paths     []string `json:"paths" bson:"paths,omitempty" yaml:"paths,omitempty"`
	FileNames []string `json:"file_names,omitempty" bson:"file_names,omitempty" yaml:"-"`
	// FileContents carries a file part's bytes, index-aligned with FileNames
	// and Paths, for a test case persisted by another process than the one
	// that captured it: the DaemonSet agent streams its test cases to
	// k8s-proxy's control plane, where the capture's temp file in Paths does
	// not exist (see conn.InlineFormFiles). []byte so JSON carries binary
	// content intact, which a string in Values does not. It rides only that
	// JSON upload: the persister writes it to the test case's assets and
	// clears it, and yaml/bson "-" keep it out of stored test cases.
	FileContents [][]byte `json:"file_contents,omitempty" bson:"-" yaml:"-"`
	// Captured names, index-aligned with FileNames, the file a part's bytes
	// are in as this process received the test case from its agent (the
	// agent client, platform/http): the test store copies a part into the
	// test case's assets, and removes the file, only from here. It is never
	// encoded, so a test case read back (a set's file, the cloud, the wire)
	// never names a file for the store to read or remove: its Paths name
	// files already kept beside it, opened only inside the recording.
	Captured []string `json:"-" bson:"-" yaml:"-"`
}

// FormPartLeftOut names a form file part a test case was stored without:
// the test store had nothing to keep the part's file from (no file a capture
// left, no contents, and no file in the recording at the path it names).
// Path is the path the part named, empty when it named none.
type FormPartLeftOut struct {
	TestSet  string
	TestCase string
	Key      string
	FileName string
	Path     string
}

// String says the part as a recording's summary lists it, a log line: its
// file name by its size and its path by FormFilePathLogText.
func (p FormPartLeftOut) String() string {
	path := "no path"
	if p.Path != "" {
		path = fmt.Sprintf("path %q", FormFilePathLogText(p.Path))
	}
	return fmt.Sprintf("%s/%s: form part %q (file %s, %s)", p.TestSet, p.TestCase, p.Key, FormFileNameLogText(p.FileName), path)
}

// FormFileNameLogText is a form part's file name as a log line or an error
// names it: by its size. The name is the app's (multipart's filename=), and
// keploy's log lines never carry the app's traffic.
func FormFileNameLogText(name string) string {
	return "(file name withheld, " + strconv.Itoa(len(name)) + " bytes)"
}

// FormFilePathLogText is a path that ends in a form part's file as a log line
// or an error names it: its folder (the recording's assets folder, or the
// capture's), and its file name, which the app's request named, by
// FormFileNameLogText. "" for "".
func FormFilePathLogText(path string) string {
	if path == "" {
		return ""
	}
	dir, base := filepath.Split(path)
	return dir + FormFileNameLogText(base)
}

// FormFilePathsInError is err, an error about a file that ends in a form
// part's file name, with each of paths written in its text as
// FormFilePathLogText writes it: the os package names the whole path in its
// errors, and keploy's recording-file helpers the path within the recording,
// plain or quoted. errors.Is and errors.As still see err. err itself when its
// text names none of paths; nil for nil.
func FormFilePathsInError(err error, paths ...string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	for _, p := range paths {
		if p == "" {
			continue
		}
		shaped := FormFilePathLogText(p)
		text = strings.ReplaceAll(text, strconv.Quote(p), strconv.Quote(shaped))
		text = strings.ReplaceAll(text, p, shaped)
	}
	if text == err.Error() {
		return err
	}
	return formFileErr{err: err, text: text}
}

// FormFileError is Err, an error about a file that ends in a form part's file
// name (each of Paths), as a caller hands it on: its text whole, for the
// user's own view (a test's report names the file the test case names), and
// LogText for a log line. A caller that logs an error it is handed finds it
// with errors.As (pkg.LoggableAnswerError).
type FormFileError struct {
	Err   error
	Paths []string
}

func (e FormFileError) Error() string { return e.Err.Error() }
func (e FormFileError) Unwrap() error { return e.Err }

// LogText is e's text as a log line carries it: each of e.Paths by
// FormFilePathLogText (FormFilePathsInError).
func (e FormFileError) LogText() string { return FormFilePathsInError(e.Err, e.Paths...).Error() }

// formFileErr is an error whose text FormFilePathsInError shaped.
type formFileErr struct {
	err  error
	text string
}

func (e formFileErr) Error() string { return e.text }
func (e formFileErr) Unwrap() error { return e.err }

// HTTPResp is an HTTP response. StreamBody is a streamed body's frames, as a
// recording keeps them in YAML (MarshalYAML). The frames are the body's
// source where a response has them, and Body is derived from them
// (http_body_source.go): edit through SetBody, VisitBody or TransformBody.
// JSON carries the body alone, one form of the stream: Keploy Cloud receives
// and serves a test case as JSON and edits its Body (the golden body), so
// frames carried beside it would go stale and outvote the edit. A test case
// read from frames has a Body that splits back into them
// (streamChunksToLegacyBody), and the replay compares a stream that kept no
// frames with its Body, read as the app's stream is read.
type HTTPResp struct {
	StatusCode    int               `json:"status_code" yaml:"status_code"` // e.g. 200
	Header        map[string]string `json:"header" yaml:"header"`
	Body          string            `json:"body" yaml:"body"`
	BodyRaw       BinaryBytes       `json:"body_raw,omitempty" yaml:"body_raw,omitempty"`
	BodyUndecoded bool              `json:"body_undecoded,omitempty" yaml:"body_undecoded,omitempty"`
	StreamBody    []HTTPStreamChunk `json:"-" yaml:"-"`
	BodySkipped   bool              `json:"body_skipped,omitempty" yaml:"body_skipped,omitempty"` // true when body was >1MB and not saved
	BodySize      int64             `json:"body_size,omitempty" yaml:"body_size,omitempty"`       // original body size in bytes when BodySkipped is true
	StatusMessage string            `json:"status_message" yaml:"status_message"`
	ProtoMajor    int               `json:"proto_major" yaml:"proto_major"`
	ProtoMinor    int               `json:"proto_minor" yaml:"proto_minor"`
	Binary        string            `json:"binary" yaml:"binary,omitempty"`
	Timestamp     time.Time         `json:"timestamp" yaml:"timestamp"`

	// HeaderLineLengths: as on HTTPReq. Recorded for a mock's response, the
	// one recorded response keploy sends back out at replay.
	HeaderLineLengths HeaderLineLengths `json:"header_line_lengths,omitempty" yaml:"header_line_lengths,omitempty"`

	// bodyOnWire: Body is the bytes the upstream sent before a fault
	// (HTTPSchema.MarshalYAML sets it on the copy it writes), so YAML keeps
	// it as they came, never split into frames (streamChunksForYAML).
	bodyOnWire bool

	// bodyCache is the flat body derived from StreamBody, shared by copies
	// of this response: HTTPResp is copied by value, so a cache field of
	// its own would not be seen by them (http_body_source.go). Not
	// serialised.
	bodyCache *respBodyCache

	// Marks: when each part of a mock's answer reached the application
	// (HTTPAnswerMarks). Replay writes each part at its recorded place. Nil
	// in a recording older than the marks, whose answer is written at once.
	Marks *HTTPAnswerMarks `json:"marks,omitempty" yaml:"marks,omitempty"`
}

// EffectiveBody returns BodyRaw as a string when BodyUndecoded is set, else Body.
func (h HTTPReq) EffectiveBody() string {
	if h.BodyUndecoded {
		return string(h.BodyRaw)
	}
	return h.Body
}

// EffectiveBodyBytes returns BodyRaw when BodyUndecoded is set, else []byte(Body).
func (h HTTPReq) EffectiveBodyBytes() []byte {
	if h.BodyUndecoded {
		return []byte(h.BodyRaw)
	}
	return []byte(h.Body)
}

// EffectiveBody returns the response's body as its source holds it: BodyRaw
// as a string when BodyUndecoded is set, the flat form of StreamBody when it
// has frames, else Body.
func (h HTTPResp) EffectiveBody() string {
	return h.BodyText()
}

// EffectiveBodyBytes returns the bytes of EffectiveBody.
func (h HTTPResp) EffectiveBodyBytes() []byte {
	if h.BodyUndecoded {
		return []byte(h.BodyRaw)
	}
	return []byte(h.BodyText())
}

// HTTPResponseHasNoBody reports whether a response carries no body whatever
// its headers say (RFC 9112 §6.3): the answer to a HEAD, an interim 1xx, 204
// or 304. Not a 101, nor a 2xx to a CONNECT: their message has no body either,
// but the connection then carries another protocol, which is no next HTTP
// message. It is the one rule for this, the proxy's framing and the replay's
// stream detection alike.
func HTTPResponseHasNoBody(reqMethod string, status int) bool {
	return reqMethod == http.MethodHead || IsInterimHTTPStatus(status) || status == http.StatusNoContent || status == http.StatusNotModified
}

// IsInterimHTTPStatus reports whether code is an interim response's (RFC 9110
// 15.2): a 1xx other than 101 (Switching Protocols). An interim response has
// no body, and the final response to the same request comes after it on the
// connection. After a 101 the connection speaks another protocol: it is final.
func IsInterimHTTPStatus(code int) bool {
	return code >= 100 && code < 200 && code != http.StatusSwitchingProtocols
}

// MongoDB's BSON DateTime is an int64 count of milliseconds, so the default
// `time.Time` -> BSON encoding silently drops nanoseconds. HTTPReq.Timestamp
// and HTTPResp.Timestamp are later used as the edges of the mock-matching
// time window, and the closing edge often lands in the exact same millisecond
// as the final MongoDB mock's `reqTimestampMock`. Truncation pushes that mock
// outside the window by a few microseconds, starving the `find` matcher.
//
// The BSON methods below persist both timestamps as RFC3339Nano strings so the
// round-trip through MongoDB preserves the original precision. MockEntry in
// mappings.go uses the same strategy (see FormatMockTimestamp).
//
// Field names on the shadow structs match the v1/v2 driver default
// (`strings.ToLower(fieldName)`) so the BSON wire shape is unchanged for every
// field except `timestamp`, which flips from BSON DateTime to BSON String.
// UnmarshalBSON transparently accepts either shape, so existing records written
// before this change continue to decode.

type httpReqBSON struct {
	Method        Method            `bson:"method"`
	ProtoMajor    int               `bson:"protomajor"`
	ProtoMinor    int               `bson:"protominor"`
	URL           string            `bson:"url"`
	URLParams     map[string]string `bson:"urlparams"`
	Header        map[string]string `bson:"header"`
	Body          string            `bson:"body"`
	BodyRaw       BinaryBytes       `bson:"bodyraw,omitempty"`
	BodyUndecoded bool              `bson:"bodyundecoded,omitempty"`
	BodyRef       BodyRef           `bson:"bodyref"`
	Binary        string            `bson:"binary"`
	Form          []FormData        `bson:"form"`
	Timestamp     string            `bson:"timestamp"`

	HeaderLineLengths HeaderLineLengths `bson:"headerlinelengths,omitempty"`
	RawFormBody       bool              `bson:"rawformbody,omitempty"`
}

type httpReqBSONReader struct {
	Method        Method            `bson:"method"`
	ProtoMajor    int               `bson:"protomajor"`
	ProtoMinor    int               `bson:"protominor"`
	URL           string            `bson:"url"`
	URLParams     map[string]string `bson:"urlparams"`
	Header        map[string]string `bson:"header"`
	Body          string            `bson:"body"`
	BodyRaw       BinaryBytes       `bson:"bodyraw,omitempty"`
	BodyUndecoded bool              `bson:"bodyundecoded,omitempty"`
	BodyRef       BodyRef           `bson:"bodyref"`
	Binary        string            `bson:"binary"`
	Form          []FormData        `bson:"form"`
	Timestamp     bson.RawValue     `bson:"timestamp"`

	HeaderLineLengths HeaderLineLengths `bson:"headerlinelengths,omitempty"`
	RawFormBody       bool              `bson:"rawformbody,omitempty"`
}

// MarshalBSON writes HTTPReq with the Timestamp field serialised as an
// RFC3339Nano string so BSON DateTime's millisecond resolution cannot truncate
// it.
func (h HTTPReq) MarshalBSON() ([]byte, error) {
	return bson.Marshal(httpReqBSON{
		Method:        h.Method,
		ProtoMajor:    h.ProtoMajor,
		ProtoMinor:    h.ProtoMinor,
		URL:           h.URL,
		URLParams:     h.URLParams,
		Header:        h.Header,
		Body:          h.Body,
		BodyRaw:       h.BodyRaw,
		BodyUndecoded: h.BodyUndecoded,
		BodyRef:       h.BodyRef,
		Binary:        h.Binary,
		Form:          h.Form,
		Timestamp:     FormatMockTimestamp(h.Timestamp),

		HeaderLineLengths: h.HeaderLineLengths,
		RawFormBody:       h.RawFormBody,
	})
}

// UnmarshalBSON reads HTTPReq, accepting either the new RFC3339Nano string
// timestamp or the legacy BSON DateTime (millisecond) shape for backward
// compatibility with records written before MarshalBSON landed. A null
// request reads as the zero HTTPReq, as the driver's default does: the driver
// passes a null or undefined value here as no bytes.
func (h *HTTPReq) UnmarshalBSON(data []byte) error {
	if len(data) == 0 {
		*h = HTTPReq{}
		return nil
	}
	var raw httpReqBSONReader
	if err := bson.Unmarshal(data, &raw); err != nil {
		return err
	}

	ts, err := decodeBSONTimestamp(raw.Timestamp)
	if err != nil {
		return fmt.Errorf("HTTPReq.UnmarshalBSON timestamp: %w", err)
	}

	*h = HTTPReq{
		Method:        raw.Method,
		ProtoMajor:    raw.ProtoMajor,
		ProtoMinor:    raw.ProtoMinor,
		URL:           raw.URL,
		URLParams:     raw.URLParams,
		Header:        raw.Header,
		Body:          raw.Body,
		BodyRaw:       raw.BodyRaw,
		BodyUndecoded: raw.BodyUndecoded,
		BodyRef:       raw.BodyRef,
		Binary:        raw.Binary,
		Form:          raw.Form,
		Timestamp:     ts,

		HeaderLineLengths: raw.HeaderLineLengths,
		RawFormBody:       raw.RawFormBody,
	}
	return nil
}

type httpRespBSON struct {
	StatusCode    int               `bson:"statuscode"`
	Header        map[string]string `bson:"header"`
	Body          string            `bson:"body"`
	BodyRaw       BinaryBytes       `bson:"bodyraw,omitempty"`
	BodyUndecoded bool              `bson:"bodyundecoded,omitempty"`
	StreamBody    []HTTPStreamChunk `bson:"streambody"`
	BodySkipped   bool              `bson:"bodyskipped"`
	BodySize      int64             `bson:"bodysize"`
	StatusMessage string            `bson:"statusmessage"`
	ProtoMajor    int               `bson:"protomajor"`
	ProtoMinor    int               `bson:"protominor"`
	Binary        string            `bson:"binary"`
	Timestamp     string            `bson:"timestamp"`

	HeaderLineLengths HeaderLineLengths    `bson:"headerlinelengths,omitempty"`
	Marks             *httpAnswerMarksBSON `bson:"marks,omitempty"`
}

type httpRespBSONReader struct {
	StatusCode    int               `bson:"statuscode"`
	Header        map[string]string `bson:"header"`
	Body          string            `bson:"body"`
	BodyRaw       BinaryBytes       `bson:"bodyraw,omitempty"`
	BodyUndecoded bool              `bson:"bodyundecoded,omitempty"`
	StreamBody    []HTTPStreamChunk `bson:"streambody"`
	BodySkipped   bool              `bson:"bodyskipped"`
	BodySize      int64             `bson:"bodysize"`
	StatusMessage string            `bson:"statusmessage"`
	ProtoMajor    int               `bson:"protomajor"`
	ProtoMinor    int               `bson:"protominor"`
	Binary        string            `bson:"binary"`
	Timestamp     bson.RawValue     `bson:"timestamp"`

	HeaderLineLengths HeaderLineLengths    `bson:"headerlinelengths,omitempty"`
	Marks             *httpAnswerMarksBSON `bson:"marks,omitempty"`
}

// MarshalBSON — see the HTTPReq version above. Same rationale. The frames are
// written with the body they make, so a reader that predates them still reads
// the body from Body; a reader that knows both takes the frames as its source.
func (h HTTPResp) MarshalBSON() ([]byte, error) {
	body := h.Body
	var stream []HTTPStreamChunk
	if len(h.StreamBody) > 0 && !h.BodyUndecoded {
		body, stream = h.storedBody(), h.StreamBody
	}
	return bson.Marshal(httpRespBSON{
		StatusCode:    h.StatusCode,
		Header:        h.Header,
		Body:          body,
		BodyRaw:       h.BodyRaw,
		BodyUndecoded: h.BodyUndecoded,
		StreamBody:    stream,
		BodySkipped:   h.BodySkipped,
		BodySize:      h.BodySize,
		StatusMessage: h.StatusMessage,
		ProtoMajor:    h.ProtoMajor,
		ProtoMinor:    h.ProtoMinor,
		Binary:        h.Binary,
		Timestamp:     FormatMockTimestamp(h.Timestamp),

		HeaderLineLengths: h.HeaderLineLengths,
		Marks:             h.Marks.toBSON(),
	})
}

// UnmarshalBSON — see the HTTPReq version above. A null response reads as
// the zero HTTPResp.
func (h *HTTPResp) UnmarshalBSON(data []byte) error {
	if len(data) == 0 {
		*h = HTTPResp{}
		return nil
	}
	var raw httpRespBSONReader
	if err := bson.Unmarshal(data, &raw); err != nil {
		return err
	}

	ts, err := decodeBSONTimestamp(raw.Timestamp)
	if err != nil {
		return fmt.Errorf("HTTPResp.UnmarshalBSON timestamp: %w", err)
	}

	*h = HTTPResp{
		StatusCode:    raw.StatusCode,
		Header:        raw.Header,
		Body:          raw.Body,
		BodyRaw:       raw.BodyRaw,
		BodyUndecoded: raw.BodyUndecoded,
		StreamBody:    raw.StreamBody,
		BodySkipped:   raw.BodySkipped,
		BodySize:      raw.BodySize,
		StatusMessage: raw.StatusMessage,
		ProtoMajor:    raw.ProtoMajor,
		ProtoMinor:    raw.ProtoMinor,
		Binary:        raw.Binary,
		Timestamp:     ts,

		HeaderLineLengths: raw.HeaderLineLengths,
	}
	// A document that already holds both copies (an earlier keploy wrote
	// Body beside StreamBody) reads the frames as the source, even if Body is
	// stale; a recording with only Body keeps it.
	if len(raw.StreamBody) > 0 && !raw.BodyUndecoded {
		h.bodyCache = &respBodyCache{}
		h.Body = h.bodyFromFrames()
	}
	if h.Marks, err = raw.Marks.marks(); err != nil {
		return fmt.Errorf("HTTPResp.UnmarshalBSON marks: %w", err)
	}
	return nil
}

// decodeBSONTimestamp handles the two on-disk shapes for HTTP and gRPC
// timestamps: the new RFC3339Nano string (preserves nanoseconds) and the
// legacy BSON DateTime (millisecond int64), read in UTC as the driver reads a
// date. An absent/null value decodes to the zero time.
func decodeBSONTimestamp(v bson.RawValue) (time.Time, error) {
	switch v.Type {
	case 0, bson.TypeNull, bson.TypeUndefined:
		return time.Time{}, nil
	case bson.TypeString:
		s, ok := v.StringValueOK()
		if !ok {
			return time.Time{}, fmt.Errorf("expected string, got malformed value")
		}
		return ParseMockTimestamp(s)
	case bson.TypeDateTime:
		dt, ok := v.DateTimeOK()
		if !ok {
			return time.Time{}, fmt.Errorf("expected DateTime, got malformed value")
		}
		return bson.DateTime(dt).Time().UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("unsupported BSON type %v for timestamp", v.Type)
	}
}
