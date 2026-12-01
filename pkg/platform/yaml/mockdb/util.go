package mockdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/wiremessage"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// EncodeMockJSON builds a NetworkTrafficDocJSON directly for HTTP-shape mocks
// (HTTP, DNS, Generic, HTTP2 — anything whose spec struct is JSON-marshal-
// clean and lives in OSS). Unlike EncodeMock, this path does NOT build a
// yaml.Node tree first, so it avoids the gopkg.in/yaml.v3 emitter/parser
// allocation cost under recording load.
//
// Redis and Kafka used to be encoded here too but their schemas moved out
// of OSS into enterprise (#4036) — they now flow through the parser-owned
// MockYAMLMapper extension hooks. Wire-message-based kinds (Mongo/MySQL/
// Postgres) still go through the legacy YAML path because their specs
// contain pre-encoded yaml.Node fields (req.Message).
func EncodeMockJSON(mock *models.Mock, logger *zap.Logger) (*yaml.NetworkTrafficDocJSON, bool, error) {
	if err := faultDropped(mock); err != nil {
		return nil, false, err
	}
	doc := &yaml.NetworkTrafficDocJSON{
		Version:      mock.Version,
		Kind:         mock.DiskKind(),
		Name:         mock.Name,
		ConnectionID: mock.ConnectionID,
		Start:        mock.Start,
		Async:        mock.Spec.Async,
		// Unified noise block: the obfuscator value-regexes (mock.Noise) plus the
		// request-body schema-noise field PATHS (mock.Spec.ReqBodyNoise keys; regex
		// values are dropped). Request-body noise is only non-empty for a kind whose
		// parser implements the schema-noise adapter and learned drift (HTTP, plus
		// Pulsar in enterprise). NewDocNoise returns nil when there is nothing to
		// write, so omitempty keeps the noise key out of the doc entirely.
		Noise: yaml.NewDocNoise(mock.Noise, mock.Spec.ReqBodyNoise),
		// The places of the call that hold a test variable's value, as a
		// kind-agnostic top-level block (nil, so omitted, for most mocks).
		// Declared-only variables (keploy.yml transforms) are never persisted.
		Variables: mock.Spec.Variables.Persisted(),
		// The places the learn step learned as a read of the application's
		// clock (models.MockSpec.Clocks), a kind-agnostic top-level block.
		Clocks: maps.Clone(mock.Spec.Clocks),
		// That the mock was written rather than recorded, how and why
		// (models.MockSpec.Authored), a kind-agnostic top-level block.
		Authored: mock.Spec.Authored.Clone(),
		// Where the call came from (models.Mock.Origin): written whenever
		// the mock has one, whatever the switch, so a rewrite keeps what
		// the decoders read (nil, so omitted, for a mock without one).
		Origin: mock.Origin.Persisted(),
	}

	var spec any
	switch mock.Kind {
	case models.HTTP:
		spec = models.HTTPSchema{
			Metadata:         mock.Spec.Metadata,
			Request:          *mock.Spec.HTTPReq,
			Response:         *mock.Spec.HTTPResp,
			Created:          mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
			Fault:            mock.Spec.Fault,
		}
	case models.DNS:
		var dnsReq models.DNSReq
		if mock.Spec.DNSReq != nil {
			dnsReq = *mock.Spec.DNSReq
		}
		var dnsResp models.DNSResp
		if mock.Spec.DNSResp != nil {
			dnsResp = *mock.Spec.DNSResp
		}
		spec = models.DNSSchema{
			Metadata:         mock.Spec.Metadata,
			Request:          dnsReq,
			Response:         dnsResp,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	case models.GENERIC:
		spec = models.GenericSchema{
			Metadata:         mock.Spec.Metadata,
			GenericRequests:  mock.Spec.GenericRequests,
			GenericResponses: mock.Spec.GenericResponses,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	case models.HTTP2:
		var http2Req models.HTTP2Req
		if mock.Spec.HTTP2Req != nil {
			http2Req = *mock.Spec.HTTP2Req
		}
		var http2Resp models.HTTP2Resp
		if mock.Spec.HTTP2Resp != nil {
			http2Resp = *mock.Spec.HTTP2Resp
		}
		spec = models.HTTP2Schema{
			Metadata:         mock.Spec.Metadata,
			Request:          http2Req,
			Response:         http2Resp,
			Created:          mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
			Fault:            mock.Spec.Fault,
		}
	case models.GRPC_EXPORT:
		spec = models.GrpcSpec{
			Metadata:         mock.Spec.Metadata,
			GrpcReq:          *mock.Spec.GRPCReq,
			GrpcResp:         *mock.Spec.GRPCResp,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
			Fault:            mock.Spec.Fault,
		}
	case models.ConnectionFailure:
		s, err := connFailureSchemaOf(mock, logger)
		if err != nil {
			return nil, true, err
		}
		spec = s
	case models.PostgresV2:
		// JSON-path spec for Postgres: serialise the raw PacketBundle
		// structs directly instead of going through req.Message.Encode
		// (yaml.Node) → MarshalDoc → yaml→JSON round-trip.
		type pgRequest struct {
			Meta         map[string]string     `json:"meta,omitempty"`
			PacketBundle postgres.PacketBundle `json:"packet_bundle"`
		}
		type pgResponse struct {
			Meta         map[string]string     `json:"meta,omitempty"`
			PacketBundle postgres.PacketBundle `json:"packet_bundle"`
		}
		type pgSpec struct {
			Metadata         map[string]string `json:"metadata"`
			Requests         []pgRequest       `json:"requests"`
			Response         []pgResponse      `json:"responses"`
			CreatedAt        int64             `json:"created,omitempty"`
			ReqTimestampMock interface{}       `json:"reqTimestampMock,omitempty"`
			ResTimestampMock interface{}       `json:"resTimestampMock,omitempty"`
		}
		reqs := make([]pgRequest, 0, len(mock.Spec.PostgresRequestsV2))
		for _, v := range mock.Spec.PostgresRequestsV2 {
			reqs = append(reqs, pgRequest{PacketBundle: v.PacketBundle})
		}
		resps := make([]pgResponse, 0, len(mock.Spec.PostgresResponsesV2))
		for _, v := range mock.Spec.PostgresResponsesV2 {
			resps = append(resps, pgResponse{PacketBundle: v.PacketBundle})
		}
		spec = pgSpec{
			Metadata:         mock.Spec.Metadata,
			Requests:         reqs,
			Response:         resps,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	case models.Mongo:
		// JSON-path spec for Mongo: emit the raw in-memory MongoRequest /
		// MongoResponse structs directly. Their Message field is already
		// `interface{}` with json tags on every concrete wire-message
		// type (MongoOpMessage, MongoOpQuery, MongoOpReply, …), so
		// encoding/json handles them natively — no yaml.Node round-trip.
		type mgSpec struct {
			Metadata         map[string]string      `json:"metadata"`
			Requests         []models.MongoRequest  `json:"requests"`
			Response         []models.MongoResponse `json:"responses"`
			CreatedAt        int64                  `json:"created,omitempty"`
			ReqTimestampMock interface{}            `json:"reqTimestampMock,omitempty"`
			ResTimestampMock interface{}            `json:"resTimestampMock,omitempty"`
		}
		spec = mgSpec{
			Metadata:         mock.Spec.Metadata,
			Requests:         mock.Spec.MongoRequests,
			Response:         mock.Spec.MongoResponses,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	case models.MySQL:
		// JSON-path spec for MySQL. mysql.Request / mysql.Response embed
		// PacketBundle whose Message is `interface{}` with JSON-ready
		// packet types, so we can emit them as-is without the
		// per-packet req.Message.Encode(...) yaml.Node dance.
		type mySpec struct {
			Metadata         map[string]string `json:"metadata"`
			Requests         []mysql.Request   `json:"requests"`
			Response         []mysql.Response  `json:"responses"`
			CreatedAt        int64             `json:"created,omitempty"`
			ReqTimestampMock interface{}       `json:"reqTimestampMock,omitempty"`
			ResTimestampMock interface{}       `json:"resTimestampMock,omitempty"`
		}
		spec = mySpec{
			Metadata:         mock.Spec.Metadata,
			Requests:         mock.Spec.MySQLRequests,
			Response:         mock.Spec.MySQLResponses,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	case models.PostgresV3:
		// JSON-path spec for the v3 Postgres parser. Mirrors
		// postgresV3YamlSpec but with json tags. PostgresV3Spec already has
		// json tags on every sub-pointer, so encoding/json handles the
		// discriminated union natively — no yaml.Node round-trip.
		//
		// Both nil-spec and Type/sub-pointer mismatches are hard rejects on
		// the YAML path; mirror that here so the JSON-path recorder cannot
		// silently persist a malformed mock that would NPE on replay.
		if mock.Spec.PostgresV3 == nil {
			utils.LogError(logger, errPostgresV3NilPayload, "refusing to marshal PostgresV3 mock with nil Spec.PostgresV3 (json path)",
				zap.String("mock_name", mock.Name),
				zap.String("mock_kind", string(mock.Kind)),
				zap.String("next_step", nextStepPostgresV3NilPayload))
			return nil, false, errPostgresV3NilPayload
		}
		if err := validatePostgresV3Spec(mock.Spec.PostgresV3); err != nil {
			utils.LogError(logger, err, "refusing to marshal PostgresV3 mock with inconsistent sub-spec (json path)",
				zap.String("mock_name", mock.Name),
				zap.String("mock_kind", string(mock.Kind)),
				zap.String("postgres_v3_type", mock.Spec.PostgresV3.Type),
				zap.String("next_step", nextStepPostgresV3NilPayload))
			return nil, false, err
		}
		type pgV3Spec struct {
			Metadata         map[string]string      `json:"metadata,omitempty"`
			PostgresV3       *models.PostgresV3Spec `json:"postgresV3"`
			ReqTimestampMock interface{}            `json:"reqTimestampMock,omitempty"`
			ResTimestampMock interface{}            `json:"resTimestampMock,omitempty"`
		}
		spec = pgV3Spec{
			Metadata:         mock.Spec.Metadata,
			PostgresV3:       mock.Spec.PostgresV3,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
	default:
		// Unknown kind — caller falls back to the legacy path.
		return nil, false, nil
	}

	// encoding/json has no lossless representation for a Go string holding
	// invalid UTF-8: it substitutes U+FFFD for every bad byte and returns NO
	// error. A gzip-encoded response body is perfectly valid HTTP and invalid
	// UTF-8, so on this path the recorder would write a corrupted body, report
	// success, and only fail at replay as an unexplained mismatch.
	//
	// Refuse instead. Tagged as a payload fault so the recorder skips and counts
	// this one mock and keeps recording (see models.ErrMockEncode) — the same
	// treatment the YAML path gives a body it cannot represent, except YAML CAN
	// represent it (as !!binary) and therefore does.
	if field, ok := firstNonUTF8Body(mock); !ok {
		err := fmt.Errorf("%w: mockdb: %s is not valid UTF-8 and the json format cannot store it losslessly; record with storageFormat yaml to keep binary bodies", models.ErrMockEncode, field)
		utils.LogError(logger, err, "refusing to write a binary body as JSON",
			zap.String("mock_name", mock.Name),
			zap.String("mock_kind", string(mock.Kind)),
			zap.String("next_step", "set storageFormat to yaml; the yaml encoder stores binary bodies as !!binary without loss"))
		return nil, true, err
	}

	specBytes, err := json.Marshal(spec)
	if err != nil {
		utils.LogError(logger, err, "failed to marshal mock spec to JSON")
		return nil, true, err
	}
	doc.Spec = specBytes
	return doc, true, nil
}

// firstNonUTF8Body reports whether every string field that can carry raw
// response/request bytes is valid UTF-8, naming the first that is not.
//
// Covers every `string` field this encoder projects that can hold arbitrary
// payload bytes: the HTTP and HTTP/2 request/response bodies. The remaining
// projected fields are headers, URLs and timestamps, and []byte fields are not
// at risk because encoding/json base64s them (Generic payloads take that path,
// and gRPC DecodedData is protoscope text).
func firstNonUTF8Body(mock *models.Mock) (string, bool) {
	if mock == nil {
		return "", true
	}
	if r := mock.Spec.HTTPReq; r != nil && !utf8.ValidString(r.Body) {
		return "the request body", false
	}
	if r := mock.Spec.HTTPResp; r != nil && !utf8.ValidString(r.Body) {
		return "the response body", false
	}
	if r := mock.Spec.HTTP2Req; r != nil && !utf8.ValidString(r.Body) {
		return "the http2 request body", false
	}
	if r := mock.Spec.HTTP2Resp; r != nil && !utf8.ValidString(r.Body) {
		return "the http2 response body", false
	}
	return "", true
}

// errMapperEncode marks a failure that came from a registered out-of-tree
// MockYAMLMapper rather than from keploy's own encoders. See its use in
// EncodeMock: mapper failures must stay fatal because they can be I/O.
var errMapperEncode = errors.New("mock encode mapper failure")

func EncodeMock(mock *models.Mock, logger *zap.Logger) (*yaml.NetworkTrafficDoc, error) {

	if err := faultDropped(mock); err != nil {
		return nil, err
	}
	yamlDoc := yaml.NetworkTrafficDoc{
		Version:      mock.Version,
		Kind:         mock.DiskKind(),
		Name:         mock.Name,
		ConnectionID: mock.ConnectionID,
		Start:        mock.Start,
		// Async-egress bookkeeping as a kind-agnostic top-level block, set on the
		// envelope (like Noise) so it survives the per-kind spec projection. nil
		// for ordinary mocks, so omitempty drops the key.
		Async: mock.Spec.Async,
		// Unified noise block (see DocNoise): obfuscator value-regexes (mock.Noise)
		// plus request-body schema-noise field PATHS (mock.Spec.ReqBodyNoise keys;
		// regex values dropped). Set before the mapper/per-kind projection runs so it
		// survives regardless of the spec envelope. NewDocNoise returns nil when
		// empty, so omitempty drops the key.
		Noise: yaml.NewDocNoise(mock.Noise, mock.Spec.ReqBodyNoise),
		// The places of the call that hold a test variable's value, as a
		// kind-agnostic top-level block (nil, so omitted, for most mocks).
		// Declared-only variables (keploy.yml transforms) are never persisted.
		Variables: mock.Spec.Variables.Persisted(),
		// The places the learn step learned as a read of the application's
		// clock (models.MockSpec.Clocks), a kind-agnostic top-level block.
		Clocks: maps.Clone(mock.Spec.Clocks),
		// That the mock was written rather than recorded, how and why
		// (models.MockSpec.Authored), a kind-agnostic top-level block.
		Authored: mock.Spec.Authored.Clone(),
		// Where the call came from (models.Mock.Origin): written whenever
		// the mock has one, whatever the switch, so a rewrite keeps what
		// the decoders read (nil, so omitted, for a mock without one).
		Origin: mock.Origin.Persisted(),
	}
	mapped, err := encodeWithMapper(mock, &yamlDoc)
	if err != nil {
		// Marked so callers do NOT classify this as a payload fault. A registered
		// MockYAMLMapper is out-of-tree code that may touch the filesystem or the
		// network (offloading large bodies to an assets dir, for example), so its
		// failure can be environmental — ENOSPC, EACCES. Treating that as
		// "skip this one mock and keep going" would silently drop EVERY mock and
		// finish with an empty test set. Only keploy's own encoders below are
		// pure enough to be safely skippable.
		wrapped := fmt.Errorf("%w: mockdb: encode mapper for kind %q: %w", errMapperEncode, mock.Kind, err)
		utils.LogError(logger, wrapped, "registered MockYAMLMapper.Encode returned an error; check the mapper for this kind", zap.String("kind", string(mock.Kind)))
		return nil, wrapped
	}
	if mapped {
		return &yamlDoc, nil
	}
	switch mock.Kind {
	case models.Mongo:
		requests := []models.RequestYaml{}
		for _, v := range mock.Spec.MongoRequests {
			req := models.RequestYaml{
				Header:    v.Header,
				ReadDelay: v.ReadDelay,
			}
			err := yaml.EncodeNode(&req.Message, v.Message)
			if err != nil {
				utils.LogError(logger, err, "failed to encode mongo request wiremessage into yaml")
				return nil, err
			}
			requests = append(requests, req)
		}
		responses := []models.ResponseYaml{}
		for _, v := range mock.Spec.MongoResponses {
			resp := models.ResponseYaml{
				Header:    v.Header,
				ReadDelay: v.ReadDelay,
			}
			err := yaml.EncodeNode(&resp.Message, v.Message)
			if err != nil {
				utils.LogError(logger, err, "failed to encode mongo response wiremessage into yaml")
				return nil, err
			}
			responses = append(responses, resp)
		}
		mongoSpec := models.MongoSpec{
			Metadata: mock.Spec.Metadata,

			Requests:         requests,
			Response:         responses,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}

		err := yaml.EncodeNode(&yamlDoc.Spec, mongoSpec)
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the mongo input-output as yaml")
			return nil, err
		}

	case models.HTTP:
		err := yaml.EncodeNode(&yamlDoc.Spec, httpSpecOf(mock))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the http input-output as yaml")
			return nil, err
		}
	case models.DNS:
		err := yaml.EncodeNode(&yamlDoc.Spec, dnsSpecOf(mock))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the dns input-output as yaml")
			return nil, err
		}
	case models.GENERIC:
		err := yaml.EncodeNode(&yamlDoc.Spec, genericSpecOf(mock))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the generic input-output as yaml")
			return nil, err
		}
	case models.PostgresV2:
		requests := []postgres.RequestYaml{}
		for _, v := range mock.Spec.PostgresRequestsV2 {

			req := postgres.RequestYaml{}
			err := yaml.EncodeNode(&req.Message, v.PacketBundle)
			if err != nil {
				utils.LogError(logger, err, "failed to encode postgres request wiremessage into yaml")
				return nil, err
			}
			requests = append(requests, req)
		}
		responses := []postgres.ResponseYaml{}
		for _, v := range mock.Spec.PostgresResponsesV2 {
			resp := postgres.ResponseYaml{}
			err := yaml.EncodeNode(&resp.Message, v.PacketBundle)
			if err != nil {
				utils.LogError(logger, err, "failed to encode postgres response wiremessage into yaml")
				return nil, err
			}
			responses = append(responses, resp)
		}

		sqlSpec := postgres.Spec{
			Metadata: mock.Spec.Metadata,

			Requests:         requests,
			Response:         responses,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
		err := yaml.EncodeNode(&yamlDoc.Spec, sqlSpec)
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the Postgres input-output as yaml")
			return nil, err
		}
	case models.GRPC_EXPORT:
		err := yaml.EncodeNode(&yamlDoc.Spec, grpcSpecOf(mock))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal gRPC of external call into yaml")
			return nil, err
		}
	case models.MySQL:
		requests := []mysql.RequestYaml{}
		for _, v := range mock.Spec.MySQLRequests {

			req := mysql.RequestYaml{
				Header: v.Header,
				Meta:   v.Meta,
			}
			err := yaml.EncodeNode(&req.Message, v.Message)
			if err != nil {
				utils.LogError(logger, err, "failed to encode mysql request wiremessage into yaml")
				return nil, err
			}
			requests = append(requests, req)
		}
		responses := []mysql.ResponseYaml{}
		for _, v := range mock.Spec.MySQLResponses {
			resp := mysql.ResponseYaml{
				Header: v.Header,
				Meta:   v.Meta,
			}
			err := yaml.EncodeNode(&resp.Message, v.Message)
			if err != nil {
				utils.LogError(logger, err, "failed to encode mysql response wiremessage into yaml")
				return nil, err
			}
			responses = append(responses, resp)
		}

		sqlSpec := mysql.Spec{
			Metadata: mock.Spec.Metadata,

			Requests:         requests,
			Response:         responses,
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
		err := yaml.EncodeNode(&yamlDoc.Spec, sqlSpec)
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the MySQL input-output as yaml")
			return nil, err
		}
	case models.HTTP2:
		err := yaml.EncodeNode(&yamlDoc.Spec, http2SpecOf(mock))
		if err != nil {
			utils.LogError(logger, err, "failed to marshal the HTTP/2 input-output as yaml")
			return nil, err
		}
	case models.ConnectionFailure:
		spec, err := connFailureSchemaOf(mock, logger)
		if err != nil {
			return nil, err
		}
		if err := yaml.EncodeNode(&yamlDoc.Spec, spec); err != nil {
			utils.LogError(logger, err, "failed to marshal the connection failure as yaml", zap.String("mock_name", mock.Name))
			return nil, err
		}
	case models.PostgresV3:
		// Single top-level Kind for all v3 Postgres sub-types. The sub-type
		// lives in mock.Spec.PostgresV3.Type and selects which of the
		// Session/Catalog/Data/Query/Generator sub-pointers is read. A nil
		// spec or a Type/pointer mismatch is a hard reject (see wave 3).
		if mock.Spec.PostgresV3 == nil {
			utils.LogError(logger, errPostgresV3NilPayload, "refusing to marshal PostgresV3 mock with nil Spec.PostgresV3",
				zap.String("mock_name", mock.Name),
				zap.String("mock_kind", string(mock.Kind)),
				zap.String("next_step", nextStepPostgresV3NilPayload))
			return nil, errPostgresV3NilPayload
		}
		if err := validatePostgresV3Spec(mock.Spec.PostgresV3); err != nil {
			utils.LogError(logger, err, "refusing to marshal PostgresV3 mock with inconsistent sub-spec",
				zap.String("mock_name", mock.Name),
				zap.String("mock_kind", string(mock.Kind)),
				zap.String("postgres_v3_type", mock.Spec.PostgresV3.Type),
				zap.String("next_step", nextStepPostgresV3NilPayload))
			return nil, err
		}
		spec := postgresV3YamlSpec{
			Metadata:         mock.Spec.Metadata,
			PostgresV3:       mock.Spec.PostgresV3,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
		if err := yaml.EncodeNode(&yamlDoc.Spec, spec); err != nil {
			utils.LogError(logger, err, "failed to marshal PostgresV3 mock as yaml",
				zap.String("mock_name", mock.Name),
				zap.String("mock_kind", string(mock.Kind)),
				zap.String("postgres_v3_type", mock.Spec.PostgresV3.Type),
				zap.String("next_step", nextStepPostgresV3Encode))
			return nil, err
		}
		// yaml.v3 v3.0.1's emitter mishandles plain strings that contain
		// embedded newlines or tabs when those scalars live under a
		// sequence (the shape PostgresV3Cells, Notices, and Rows produce).
		// It picks a literal block scalar `|N-` whose indent indicator
		// races with the parent sequence's offset, so the same document
		// the recorder just wrote fails to load on replay with either
		// "found a tab character where an indentation space is expected"
		// or "did not find expected key". Sanitize the encoded Spec
		// in-place so every unsafe string scalar moves to a DoubleQuoted
		// scalar before yamlLib.Marshal flattens the tree to bytes.
		// Custom MarshalYAML on PostgresV3Cell already covers Cells; the
		// post-encode walk catches everything else (SQLNormalized, Notice
		// messages, table-data column values, etc.) without per-field
		// schema churn.
		sanitizeYAMLStringNodes(&yamlDoc.Spec)
	default:
		utils.LogError(logger, nil, "failed to marshal the recorded mock into yaml due to invalid kind of mock")
		return nil, errors.New("type of mock is invalid")
	}

	return &yamlDoc, nil
}

// ---------------------------------------------------------------------------
// PostgresV3 YAML Spec envelopes — one per Kind. Each carries the
// metadata + the typed payload + timestamps.
// ---------------------------------------------------------------------------

// Remediation strings attached to PostgresV3 yaml encode/decode errors
// via the structured `next_step` field. Kept here so both halves of
// the switch use identical guidance and operators get a consistent
// signal in logs.
const (
	nextStepPostgresV3Encode = "The mock could not be serialised to yaml — inspect mock_name + mock_kind for the offending record, then check the PostgresV3*Spec struct for YAML-specific failure modes: embedded NUL bytes or other control characters (yaml.v3 rejects them outright), invalid UTF-8 in any string field (e.g. raw binary leaking into an un-base64'd column cell), or anchor/alias cycles in map-typed fields. Re-record the affected test-set if the source data is corrupt. (Gob-path issues like nil slice elements are tracked separately — this remediation covers the yaml marshal path only.)"
	nextStepPostgresV3Decode = "The stored PostgresV3 yaml block could not be parsed — verify `kind: PostgresV3` at the top of the doc and that the spec carries `postgresV3.type` with one of: session, catalog, data, query, generator. If the file was edited by hand, restore from source-of-truth or re-record; otherwise upgrade keploy so the running binary matches the on-disk schema."
	// nextStepPostgresV3NilPayload — emitted when the kind-specific
	// payload pointer is nil on either side of the yaml cycle.
	// Accepting a nil pointer would either write `<field>: null` to
	// disk (breaking downstream replay code which dereferences the
	// payload unconditionally), or silently load an invalid mock into
	// memory. Fail fast and tell the caller what to check.
	nextStepPostgresV3NilPayload = "The PostgresV3 mock is missing its typed payload — mock.Spec.PostgresV3 must be non-nil AND the sub-pointer matching Type must be non-nil (Type=\"session\" requires Session, Type=\"query\" requires Query, etc.). Check the call site that constructed the mock (recorder encode path or unit-test fixture) and ensure both Type and the matching *Spec are populated before persistence; if this surfaced during a load, the on-disk record is corrupt and the test-set should be re-recorded."
)

// errPostgresV3NilPayload is returned from EncodeMock / DecodeMocks
// when a PostgresV3* mock arrives without its kind-specific payload.
// Kept as a typed error so callers can match on it if they want to
// skip/repair instead of aborting the whole file — the default mock
// pipeline surfaces it all the way up and aborts record/replay,
// which is the right behaviour because a null payload silently
// corrupts replay.
var errPostgresV3NilPayload = errors.New("postgres_v3 mock has no typed payload")

// errPacketWithoutHeader is a MySQL or Mongo packet whose document has no
// header. The recorders write one for every packet, and the header types the
// packet's message, so the mock cannot be decoded. A mock file cut off
// mid-write ends this way: YAML cannot tell a document that stops after a
// packet's "- header:" from a complete one, so the decode is where it shows.
var errPacketWithoutHeader = errors.New("packet has no header; the document is incomplete, as a mock file cut off mid-write leaves it")

// postgresV3YamlSpec is the single on-disk envelope for v3 Postgres
// mocks. The typed sub-pointer lives under `spec.postgresV3` with its
// discriminator under `spec.postgresV3.type`. There is no per-sub-type
// envelope any more — wave 3 collapsed them.
type postgresV3YamlSpec struct {
	Metadata         map[string]string      `yaml:"metadata,omitempty"`
	PostgresV3       *models.PostgresV3Spec `yaml:"postgresV3"`
	ReqTimestampMock time.Time              `yaml:"reqTimestampMock,omitempty"`
	ResTimestampMock time.Time              `yaml:"resTimestampMock,omitempty"`
}

// validatePostgresV3Spec enforces the PostgresV3Spec invariant: Type
// names one of the five sub-types, and the matching pointer field must
// be non-nil. Inconsistent Type (e.g., Type="query" with Query nil) is
// a hard reject — silently dropping the mismatch would let a corrupt
// record round-trip through disk and NPE at replay time.
//
// Design choice (wave 3): when Type names one pointer but another is
// also populated (Type="query" with both Query and Session non-nil),
// the Type-matched pointer wins; the other is silently ignored. This
// keeps hand-edited mocks tolerant for the common "user pasted the
// wrong field but set Type correctly" case, and documents the read
// order so analytics consumers don't have to guess. If both fields
// were treated as errors, editing mocks would become brittle; if
// neither were validated, replay-time NPEs would surface in
// hard-to-diagnose places. Validating Type→pointer presence is the
// middle ground.
func validatePostgresV3Spec(s *models.PostgresV3Spec) error {
	if s == nil {
		return errPostgresV3NilPayload
	}
	switch s.Type {
	case models.PostgresV3TypeSession:
		if s.Session == nil {
			return errPostgresV3NilPayload
		}
	case models.PostgresV3TypeCatalog:
		if s.Catalog == nil {
			return errPostgresV3NilPayload
		}
	case models.PostgresV3TypeData:
		if s.Data == nil {
			return errPostgresV3NilPayload
		}
	case models.PostgresV3TypeQuery:
		if s.Query == nil {
			return errPostgresV3NilPayload
		}
	case models.PostgresV3TypeGenerator:
		if s.Generator == nil {
			return errPostgresV3NilPayload
		}
	default:
		return fmt.Errorf("postgres_v3 mock has unknown sub-type %q (want one of: session, catalog, data, query, generator)", s.Type)
	}
	return nil
}

// DecodeMocks decodes YAML mock documents into mocks. A document it cannot
// read (a kind this keploy does not know, a connection failure it cannot
// replay) is skipped, with an ERROR that says why.
func DecodeMocks(yamlMocks []*yaml.NetworkTrafficDoc, logger *zap.Logger) ([]*models.Mock, error) {
	return decodeMocks(yamlMocks, logger, false)
}

// decodeMocks is DecodeMocks for a read (rewrite false) or for a rewrite of
// the mock file, which keeps every document it skips as written and so reports
// the skip at Debug (see skipConnFailure).
func decodeMocks(yamlMocks []*yaml.NetworkTrafficDoc, logger *zap.Logger, rewrite bool) ([]*models.Mock, error) {
	mocks := []*models.Mock{}

	for _, m := range yamlMocks {
		mock := models.Mock{
			Version:      m.Version,
			Name:         m.Name,
			Kind:         m.Kind,
			Noise:        m.Noise.ValueNoise(),
			ConnectionID: m.ConnectionID,
			Start:        m.Start,
			Origin:       m.Origin,
		}
		// A fault is read on an HTTP or a gRPC call only (the cases below). Any other
		// kind's schema has no place for one and would drop it, serving
		// the recorded answer whole: such a document with a `fault:` key
		// is skipped instead (faultSupported), and the read says why.
		if !models.EnactsFaults(m.Kind) {
			mock.Spec.Fault = yamlSpecFault(&m.Spec)
			if !faultSupported(&mock, logger, rewrite) {
				continue
			}
		}
		mapped, err := decodeWithMapper(m, &mock)
		if err != nil {
			wrapped := fmt.Errorf("mockdb: decode mapper for mock %q kind %q: %w", m.Name, m.Kind, err)
			utils.LogError(logger, wrapped, "registered MockYAMLMapper.Decode returned an error; check the mapper for this kind and that the on-disk yaml matches its schema", zap.String("mock name", m.Name), zap.String("kind", string(m.Kind)))
			return nil, wrapped
		}
		if mapped {
			// Restore kind-agnostic schema-noise carried on the doc envelope
			// (the per-kind mapper rebuilt mock.Spec and can't know about it).
			// Sourced from the unified noise.req block.
			if rb := yaml.ResolveReqBodyNoise(m.Noise); len(rb) > 0 {
				mock.Spec.ReqBodyNoise = rb
			}
			// Restore the kind-agnostic async block off the doc envelope
			// (the per-kind mapper rebuilt mock.Spec and can't know about it).
			// No in-tree kind is both mapper-registered AND async-capable today
			// (only HTTP sets Async, and HTTP is a builtin that never takes this
			// mapped branch) — this guards a future mapper-registered AsyncParser.
			mock.Spec.Async = m.Async
			mock.Spec.Variables = m.Variables.Clone()
			mock.Spec.Clocks = maps.Clone(m.Clocks)
			mock.Spec.Authored = m.Authored.Clone()
			mock.Origin = m.Origin // the mapper may have rebuilt the mock whole
			mocks = append(mocks, &mock)
			continue
		}
		mockCheck := strings.Split(string(m.Kind), "-")
		if len(mockCheck) > 1 {
			logger.Debug("This dependency does not belong to open source version, will be skipped", zap.String("mock kind:", string(m.Kind)))
			continue
		}
		switch m.Kind {
		case models.HTTP, models.HTTPFault:
			httpSpec := models.HTTPSchema{}
			err := m.Spec.Decode(&httpSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into http mock", zap.String("mock name", m.Name))
				return nil, err
			}

			mock.Spec = models.MockSpec{
				Metadata: httpSpec.Metadata,

				HTTPReq:          &httpSpec.Request,
				HTTPResp:         &httpSpec.Response,
				Created:          httpSpec.Created,
				ReqTimestampMock: httpSpec.ReqTimestampMock,
				ResTimestampMock: httpSpec.ResTimestampMock,
				Fault:            httpSpec.Fault,
			}
			mock.Kind = models.HTTP
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.DNS:
			dnsSpec := models.DNSSchema{}
			err := m.Spec.Decode(&dnsSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into dns mock", zap.String("mock name", m.Name))
				return nil, err
			}
			metadata := dnsSpec.Metadata
			if metadata == nil {
				metadata = map[string]string{}
			}
			mock.Spec = models.MockSpec{
				Metadata: metadata,

				DNSReq:           &dnsSpec.Request,
				DNSResp:          &dnsSpec.Response,
				ReqTimestampMock: dnsSpec.ReqTimestampMock,
				ResTimestampMock: dnsSpec.ResTimestampMock,
			}
		case models.Mongo:
			mongoSpec := models.MongoSpec{}
			err := m.Spec.Decode(&mongoSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into mongo mock", zap.String("mock name", m.Name))
				return nil, err
			}

			mockSpec, err := decodeMongoMessage(&mongoSpec, logger)
			if err != nil {
				return nil, fmt.Errorf("mock %q (%s): %w", m.Name, m.Kind, err)
			}
			mock.Spec = *mockSpec
		case models.GRPC_EXPORT, models.GRPCFault:
			grpcSpec := models.GrpcSpec{}
			err := m.Spec.Decode(&grpcSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into grpc mock", zap.String("mock name", m.Name))
				return nil, err
			}
			mock.Spec = models.MockSpec{
				Metadata: grpcSpec.Metadata,

				GRPCResp:         &grpcSpec.GrpcResp,
				GRPCReq:          &grpcSpec.GrpcReq,
				ReqTimestampMock: grpcSpec.ReqTimestampMock,
				ResTimestampMock: grpcSpec.ResTimestampMock,
				Fault:            grpcSpec.Fault,
			}
			mock.Kind = models.GRPC_EXPORT
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.GENERIC:
			genericSpec := models.GenericSchema{}
			err := m.Spec.Decode(&genericSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into generic mock", zap.String("mock name", m.Name))
				return nil, err
			}
			mock.Spec = models.MockSpec{
				Metadata: genericSpec.Metadata,

				GenericRequests:  genericSpec.GenericRequests,
				GenericResponses: genericSpec.GenericResponses,
				ReqTimestampMock: genericSpec.ReqTimestampMock,
				ResTimestampMock: genericSpec.ResTimestampMock,
			}
		case models.PostgresV2:

			PostSpec := postgres.Spec{}
			err := m.Spec.Decode(&PostSpec)

			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into postgresV2 mock", zap.String("mock name", m.Name))
				return nil, err
			}

			// Convert YAML-friendly Spec to in-memory MockSpec with decoded PacketBundles
			mockSpec, err := decodePostgresV2Message(logger, &PostSpec)
			if err != nil {
				return nil, err
			}
			mock.Spec = *mockSpec
		case models.MySQL:
			mySQLSpec := mysql.Spec{}
			err := m.Spec.Decode(&mySQLSpec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into mysql mock", zap.String("mock name", m.Name))
				return nil, err
			}

			mockSpec, err := decodeMySQLMessage(context.Background(), logger, &mySQLSpec)
			if err != nil {
				return nil, fmt.Errorf("mock %q (%s): %w", m.Name, m.Kind, err)
			}
			mock.Spec = *mockSpec
		case models.HTTP2, models.HTTP2Fault:
			http2Spec := models.HTTP2Schema{}
			err := m.Spec.Decode(&http2Spec)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal a yaml doc into http2 mock", zap.String("mock name", m.Name))
				return nil, err
			}
			mock.Spec = models.MockSpec{
				Metadata: http2Spec.Metadata,

				HTTP2Req:         &http2Spec.Request,
				HTTP2Resp:        &http2Spec.Response,
				Created:          http2Spec.Created,
				ReqTimestampMock: http2Spec.ReqTimestampMock,
				ResTimestampMock: http2Spec.ResTimestampMock,
				Fault:            http2Spec.Fault,
			}
			mock.Kind = models.HTTP2
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.PostgresV3:
			var spec postgresV3YamlSpec
			if err := m.Spec.Decode(&spec); err != nil {
				utils.LogError(logger, err, "failed to unmarshal PostgresV3 yaml",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("next_step", nextStepPostgresV3Decode))
				return nil, err
			}
			if spec.PostgresV3 == nil {
				utils.LogError(logger, errPostgresV3NilPayload, "PostgresV3 yaml block missing typed payload",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("next_step", nextStepPostgresV3NilPayload))
				return nil, errPostgresV3NilPayload
			}
			if err := validatePostgresV3Spec(spec.PostgresV3); err != nil {
				utils.LogError(logger, err, "PostgresV3 yaml block has inconsistent sub-spec",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("postgres_v3_type", spec.PostgresV3.Type),
					zap.String("next_step", nextStepPostgresV3NilPayload))
				return nil, err
			}
			mock.Spec = models.MockSpec{
				Metadata:         spec.Metadata,
				PostgresV3:       spec.PostgresV3,
				ReqTimestampMock: spec.ReqTimestampMock,
				ResTimestampMock: spec.ResTimestampMock,
			}
		case models.ConnectionFailure:
			s, err := decodeConnFailureYAML(&m.Spec)
			if err != nil {
				skipConnFailure(logger, m.Name, err, rewrite)
				continue
			}
			mock.Spec = connFailureSpecOf(s)
			if !connFailureSupported(&mock, logger, rewrite) {
				continue
			}
		default:
			logUnknownKind(logger, m.Name, m.Kind, rewrite)
			continue
		}
		// Restore kind-agnostic schema-noise carried on the doc envelope onto the
		// freshly-built spec (the per-kind switch above replaced mock.Spec
		// wholesale). Uniform across parsers — HTTP included. Sourced from the
		// unified noise.req block.
		if rb := yaml.ResolveReqBodyNoise(m.Noise); len(rb) > 0 {
			mock.Spec.ReqBodyNoise = rb
		}
		mock.Spec.Async = m.Async                 // kind-agnostic async block off the doc envelope
		mock.Spec.Variables = m.Variables.Clone() // kind-agnostic, like async
		mock.Spec.Clocks = maps.Clone(m.Clocks)   // kind-agnostic, like variables
		mock.Spec.Authored = m.Authored.Clone()   // kind-agnostic, like clocks
		mocks = append(mocks, &mock)
	}

	return mocks, nil
}

// connFailureSchemaOf is the on-disk spec of a connection-failure mock, for
// both encoders. A mock this keploy would refuse to read back is refused here
// too, so a recording never holds one.
func connFailureSchemaOf(mock *models.Mock, logger *zap.Logger) (models.ConnFailureSchema, error) {
	if err := mock.ValidateConnFailure(); err != nil {
		utils.LogError(logger, err, "refusing to write an invalid connection failure mock", zap.String("mock_name", mock.Name))
		return models.ConnFailureSchema{}, err
	}
	return models.ConnFailureSchema{
		Metadata:         mock.Spec.Metadata,
		ConnFailureSpec:  *mock.Spec.ConnFailure,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
	}, nil
}

// connFailureSpecOf is the in-memory spec of a decoded connection failure.
func connFailureSpecOf(s models.ConnFailureSchema) models.MockSpec {
	cf := s.ConnFailureSpec
	return models.MockSpec{
		Metadata:         s.Metadata,
		ConnFailure:      &cf,
		ReqTimestampMock: s.ReqTimestampMock,
		ResTimestampMock: s.ResTimestampMock,
	}
}

// decodeConnFailureYAML decodes a connection failure's spec strictly. A field
// the format does not have is refused (models.CheckConnFailureFields), and so
// is a field whose value is not of the format's type (connFailureShapes): the
// document was written by a newer keploy, or edited by hand, and reading it as
// far as this keploy understands it would replay it without what it says. The
// caller skips it (skipConnFailure). The checks are the JSON decoder's, so a
// document gets the same verdict, with the same message, in either format;
// yaml.v3 alone would also take `cause: 111` as text and `2026-10-08` as a time.
func decodeConnFailureYAML(spec *yamlLib.Node) (models.ConnFailureSchema, error) {
	var s models.ConnFailureSchema
	switch {
	case spec.Kind == 0 || yamlNull(spec):
		return s, errConnFailureNoSpec
	case spec.Kind != yamlLib.MappingNode:
		return s, connFailureUndecodable(errConnFailureSpecNotMap)
	}
	// In sorted order, as the JSON decoder checks them, so a document with
	// more than one fault names the same field in either format.
	values := make(map[string]*yamlLib.Node, len(spec.Content)/2)
	names := make([]string, 0, len(spec.Content)/2)
	for i := 0; i+1 < len(spec.Content); i += 2 {
		names = append(names, spec.Content[i].Value)
		values[spec.Content[i].Value] = spec.Content[i+1]
	}
	slices.Sort(names)
	if err := models.CheckConnFailureFields(names); err != nil {
		return s, err
	}
	for _, name := range names {
		if !yamlHasShape(values[name], connFailureShapes[name]) {
			return s, connFailureUndecodable(wrongShape(name))
		}
	}
	if err := spec.Decode(&s); err != nil {
		return s, connFailureUndecodable(err)
	}
	return s, nil
}

// decodeConnFailureJSON is decodeConnFailureYAML for a JSON mock file. The
// field names are checked exactly as written (encoding/json would match
// "Address" to "address"), in sorted order, as the YAML decoder checks them.
func decodeConnFailureJSON(spec json.RawMessage) (models.ConnFailureSchema, error) {
	var s models.ConnFailureSchema
	trimmed := bytes.TrimSpace(spec)
	switch {
	case len(trimmed) == 0 || string(trimmed) == "null":
		return s, errConnFailureNoSpec
	case trimmed[0] != '{':
		return s, connFailureUndecodable(errConnFailureSpecNotMap)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(spec, &fields); err != nil {
		return s, connFailureUndecodable(err)
	}
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	slices.Sort(names)
	if err := models.CheckConnFailureFields(names); err != nil {
		return s, err
	}
	for _, name := range names {
		if !jsonHasShape(fields[name], connFailureShapes[name]) {
			return s, connFailureUndecodable(wrongShape(name))
		}
	}
	if err := json.Unmarshal(spec, &s); err != nil {
		return s, connFailureUndecodable(err)
	}
	return s, nil
}

// cfShape is the type of a field of a connection failure's on-disk spec.
type cfShape int

const (
	cfText    cfShape = iota // a string
	cfTime                   // an RFC 3339 time, as encoding/json reads one
	cfTextMap                // a map of strings
)

// connFailureShapes is the type of every field of models.ConnFailureSchema.
// A null value is the field's zero value in both formats, as encoding/json
// and yaml.v3 both read it. TestConnFailureShapesCoverTheFormat pins the keys
// to the format's fields.
var connFailureShapes = map[string]cfShape{
	"metadata":         cfTextMap,
	"address":          cfText,
	"host":             cfText,
	"phase":            cfText,
	"outcome":          cfText,
	"cause":            cfText,
	"reqTimestampMock": cfTime,
	"resTimestampMock": cfTime,
}

var (
	errConnFailureNoSpec     = errors.New("the connection failure has no spec")
	errConnFailureSpecNotMap = errors.New("its spec is not a map")
)

// wrongShape is the error for a field whose value is not of its type.
func wrongShape(name string) error {
	switch connFailureShapes[name] {
	case cfTime:
		return fmt.Errorf("field %q is not an RFC 3339 time", name)
	case cfTextMap:
		return fmt.Errorf("field %q is not a map of text", name)
	default:
		return fmt.Errorf("field %q is not text", name)
	}
}

func yamlNull(n *yamlLib.Node) bool {
	return n.Kind == yamlLib.ScalarNode && n.ShortTag() == "!!null"
}

func yamlHasShape(n *yamlLib.Node, shape cfShape) bool {
	if yamlNull(n) {
		return true
	}
	switch shape {
	case cfTextMap:
		if n.Kind != yamlLib.MappingNode {
			return false
		}
		for i := 1; i < len(n.Content); i += 2 {
			if !yamlHasShape(n.Content[i], cfText) {
				return false
			}
		}
		return true
	case cfTime:
		tag := n.ShortTag()
		return n.Kind == yamlLib.ScalarNode && (tag == "!!str" || tag == "!!timestamp") && jsonTime(strconv.Quote(n.Value))
	default:
		return n.Kind == yamlLib.ScalarNode && n.ShortTag() == "!!str"
	}
}

func jsonHasShape(raw json.RawMessage, shape cfShape) bool {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		return true
	}
	switch shape {
	case cfTextMap:
		var m map[string]json.RawMessage
		if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &m) != nil {
			return false
		}
		for _, v := range m {
			if !jsonHasShape(v, cfText) {
				return false
			}
		}
		return true
	case cfTime:
		return len(raw) > 0 && raw[0] == '"' && jsonTime(string(raw))
	default:
		return len(raw) > 0 && raw[0] == '"'
	}
}

// jsonTime reports whether quoted (a JSON string) is a time encoding/json
// reads into a time.Time.
func jsonTime(quoted string) bool {
	var t time.Time
	return t.UnmarshalJSON([]byte(quoted)) == nil
}

// connFailureUndecodable is the error for a connection failure whose spec does
// not decode as this keploy's format: a field whose type a newer keploy
// changed, or a hand edit.
func connFailureUndecodable(err error) error {
	return fmt.Errorf("the connection failure does not decode as this keploy's format, so it was written by a newer keploy or edited by hand (%v); upgrade keploy, or fix or re-record the mock", err)
}

// connFailureSupported validates a decoded connection failure, and skips
// (skipConnFailure) one this keploy does not support (a phase or outcome from
// a newer keploy) or a malformed one.
func connFailureSupported(mock *models.Mock, logger *zap.Logger, rewrite bool) bool {
	err := mock.ValidateConnFailure()
	if err == nil {
		return true
	}
	skipConnFailure(logger, mock.Name, err, rewrite)
	return false
}

// faultDropped is why mock is not written: a fault on a call of a kind other
// than HTTP and gRPC (Mock.ValidateFault). No such kind's document has a
// place for one, so the write would drop the fault and leave the recorded
// answer for a replay to serve whole. nil for every other mock: an HTTP or a
// gRPC mock's fault is written as it is (kind HttpFault, GrpcFault), for the
// reader to enact or refuse.
func faultDropped(mock *models.Mock) error {
	if mock.Kind == models.HTTP || mock.Kind == models.GRPC_EXPORT {
		return nil
	}
	return mock.ValidateFault()
}

// yamlSpecFault is the fault under a document spec's `fault:` key, found
// the way the YAML decoder finds models.HTTPSchema's Fault on an HTTP call:
// the key itself, or one a merge key (`<<:`) brings in, of a spec given in
// place or by an alias. nil for a spec with none, or one that is no
// mapping. A value that is no fault (a hand edit, null included) reads as
// one of no kind, which no keploy enacts.
func yamlSpecFault(spec *yamlLib.Node) *models.Fault {
	var s struct {
		Fault yamlLib.Node `yaml:"fault"`
	}
	// An error leaves s.Fault as the decoder left it: unset for a spec that
	// is no mapping, which its kind's own decode refuses too, and the first
	// of a key given twice.
	_ = spec.Decode(&s)
	if s.Fault.Kind == 0 {
		return nil
	}
	f := &models.Fault{}
	_ = s.Fault.Decode(f) // a value that is no fault stays one of no kind
	return f
}

// jsonSpecFault is yamlSpecFault for an NDJSON document's spec, found the
// way encoding/json finds models.HTTPSchema's Fault: by a key that unescapes
// to "fault" in any case ("Fault", "FAULT", "\u0066ault"), the last such key
// of the spec's own object, never one inside a value. A text search for
// `"fault"` misses the others, and a document of any kind but HTTP that
// holds one would be served whole.
func jsonSpecFault(spec json.RawMessage) *models.Fault {
	var s struct {
		Fault json.RawMessage `json:"fault"`
	}
	// An error leaves s.Fault nil: of the valid JSON an NDJSON document's
	// spec is, only one that is no object fails, and so does its kind's
	// own decode.
	_ = json.Unmarshal(spec, &s)
	if s.Fault == nil {
		return nil
	}
	f := &models.Fault{}
	_ = json.Unmarshal(s.Fault, f) // a value that is no fault (null included) stays one of no kind
	return f
}

// faultKindSupported is faultSupported for a mock read from a document of
// kind docKind, which must go with its fault (models.FaultKindMismatch): a
// fault under kind Http, the kind an older keploy serves whole, or kind
// HttpFault with no fault, is skipped, never served, and the read says why.
func faultKindSupported(docKind models.Kind, mock *models.Mock, logger *zap.Logger, rewrite bool) bool {
	why := models.FaultKindMismatch(docKind, mock.Spec.Fault)
	if why == "" {
		return faultSupported(mock, logger, rewrite)
	}
	err := fmt.Errorf("%w: mock %q: %s", models.ErrFaultUnsupported, mock.Name, why)
	if rewrite {
		logger.Debug("kept as written: a mock whose kind does not go with its fault", zap.String("mock", mock.Name), zap.Error(err))
		return false
	}
	utils.LogError(logger, err, "skipping a mock whose kind does not go with its fault",
		zap.String("mock", mock.Name), zap.String("kind", string(docKind)))
	return false
}

// faultSupported validates a decoded mock's fault (Mock.ValidateFault), and
// skips one this keploy cannot enact: a kind or a spelling from a newer
// keploy, a hand edit, or a fault on a call of a protocol it enacts none for.
// Skipped, it is never served (not its head, not as a whole answer), and the
// read says why, as for a connection failure (skipConnFailure).
func faultSupported(mock *models.Mock, logger *zap.Logger, rewrite bool) bool {
	err := mock.ValidateFault()
	if err == nil {
		return true
	}
	if rewrite {
		logger.Debug("kept as written: a mock whose fault this keploy cannot enact", zap.String("mock", mock.Name), zap.Error(err))
		return false
	}
	utils.LogError(logger, err, "skipping a mock whose fault this keploy cannot enact",
		zap.String("mock", mock.Name),
		zap.String("keploy_version", keployVersion()),
		zap.String("next_step", "if the error says to upgrade, the mock was recorded by a newer keploy: upgrade keploy to replay it; otherwise fix or re-record the mock"))
	return false
}

// skipConnFailure logs why a connection failure this keploy skips is skipped.
// It is skipped, not fatal, the way a mock of an unknown kind is: it cannot be
// replayed faithfully, and failing the whole test set over it would also stop
// every test that does not depend on it. A read of the set says so at ERROR,
// once per read; a rewrite (rewrite), which keeps the document as written (see
// nextDoc) and follows a read that already said so, says it at Debug. The
// caller's logger names the mock file, since mock names repeat in every test
// set.
func skipConnFailure(logger *zap.Logger, name string, err error, rewrite bool) {
	if rewrite {
		logger.Debug("kept as written: a connection failure mock this keploy cannot replay", zap.String("mock", name), zap.Error(err))
		return
	}
	utils.LogError(logger, err, "skipping a connection failure mock this keploy cannot replay",
		zap.String("mock", name),
		zap.String("keploy_version", keployVersion()),
		zap.String("next_step", "if the error says to upgrade, the mock was recorded by a newer keploy: upgrade keploy to replay it; otherwise fix or re-record the mock"))
}

// logUnknownKind reports a mock document of a kind this keploy cannot read,
// which is then skipped. Which of three it is, this keploy cannot tell: a kind
// from a newer keploy, one only keploy enterprise reads, or one an older keploy
// wrote in a format this one no longer reads (the legacy Postgres and SQL
// kinds), so the message names all three. A document with no kind at all is
// not one of them: it is empty or commented out, and says so. A rewrite keeps
// the document as written and reports it at Debug (see skipConnFailure). The
// caller's logger names the mock file.
func logUnknownKind(logger *zap.Logger, name string, kind models.Kind, rewrite bool) {
	switch {
	case rewrite:
		logger.Debug("kept as written: a mock document this keploy cannot read", zap.String("kind", string(kind)), zap.String("mock", name))
	case kind == "":
		utils.LogError(logger, nil, "skipping a mock document with no kind (empty or commented out)",
			zap.String("mock", name),
			zap.String("next_step", "give the document its kind back, or delete it"))
	default:
		utils.LogError(logger, nil, fmt.Sprintf("this keploy cannot read mock kind %q, so it skips the mock: it was recorded by a newer keploy, needs keploy enterprise, or uses a format this keploy no longer reads", kind),
			zap.String("kind", string(kind)),
			zap.String("mock", name),
			zap.String("keploy_version", keployVersion()),
			zap.String("next_step", "upgrade keploy, use keploy enterprise, or re-record the test set"))
	}
}

// warnConnFailuresNotReplayed logs, once per read of a test set's mocks, that
// the set holds connection failures this keploy reads but does not replay, so
// that a test which fails because a refused or failed connection did not
// happen at replay says why.
func warnConnFailuresNotReplayed(logger *zap.Logger, testSetID string, n int) {
	if n == 0 {
		return
	}
	what, them := "connection-failure mocks", "them"
	if n == 1 {
		what, them = "connection-failure mock", "it"
	}
	logger.Warn(fmt.Sprintf("%d %s in %s: keploy %s reads %s but cannot replay %s; tests that depend on a refused or failed connection may fail; upgrade keploy",
		n, what, testSetID, keployVersion(), them, them),
		zap.String("testSetID", testSetID),
		zap.Int("connectionFailures", n))
}

// keployVersion is this binary's version for log lines; a build without one
// (go run, go test) says so instead of logging an empty string.
func keployVersion() string {
	if utils.Version == "" {
		return "unknown (development build)"
	}
	return utils.Version
}

func decodeMySQLMessage(_ context.Context, logger *zap.Logger, yamlSpec *mysql.Spec) (*models.MockSpec, error) {
	mockSpec := models.MockSpec{
		Metadata: yamlSpec.Metadata,

		Created:          yamlSpec.CreatedAt,
		ReqTimestampMock: yamlSpec.ReqTimestampMock,
		ResTimestampMock: yamlSpec.ResTimestampMock,
	}

	// Decode the requests

	requests := []mysql.Request{}
	for i, v := range yamlSpec.Requests {
		if v.Header == nil {
			return nil, fmt.Errorf("mysql request %d: %w", i, errPacketWithoutHeader)
		}
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: v.Header,
				Meta:   v.Meta,
			},
		}

		switch v.Header.Type {
		// connection phase

		case mysql.SSLRequest:
			msg := &mysql.SSLRequestPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql SSLRequestPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.HandshakeResponse41:
			msg := &mysql.HandshakeResponse41Packet{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql HandshakeResponse41Packet")
				return nil, err
			}
			req.Message = msg

		case mysql.CachingSha2PasswordToString(mysql.RequestPublicKey):
			var msg string
			err := v.Message.Decode(&msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql (string) RequestPublicKey")
				return nil, err
			}
			req.Message = msg

		case mysql.EncryptedPassword:
			var msg string
			err := v.Message.Decode(&msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql (string) encrypted_password")
				return nil, err
			}
			req.Message = msg
		case mysql.PlainPassword:
			var msg string
			err := v.Message.Decode(&msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql (string) plain_password")
				return nil, err
			}
			req.Message = msg

		// command phase

		// utility packets
		case mysql.CommandStatusToString(mysql.COM_QUIT):
			msg := &mysql.QuitPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql QuitPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_INIT_DB):
			msg := &mysql.InitDBPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql InitDBPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_STATISTICS):
			msg := &mysql.StatisticsPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StatisticsPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_DEBUG):
			msg := &mysql.DebugPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql DebugPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_PING):
			msg := &mysql.PingPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql PingPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_CHANGE_USER):
			msg := &mysql.ChangeUserPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql ChangeUserPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION):
			msg := &mysql.ResetConnectionPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql ResetConnectionPacket")
				return nil, err
			}
			req.Message = msg

		// case mysql.CommandStatusToString(mysql.COM_SET_OPTION):	// not supported yet

		// query packets
		case mysql.CommandStatusToString(mysql.COM_QUERY):
			msg := &mysql.QueryPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql QueryPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_STMT_PREPARE):
			msg := &mysql.StmtPreparePacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StmtPreparePacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE):
			msg := &mysql.StmtExecutePacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StmtExecutePacket")
				return nil, err
			}
			req.Message = msg

		// case mysql.CommandStatusToString(mysql.COM_FETCH): // not supported yet

		case mysql.CommandStatusToString(mysql.COM_STMT_CLOSE):
			msg := &mysql.StmtClosePacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StmtClosePacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_STMT_RESET):
			msg := &mysql.StmtResetPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StmtResetPacket")
				return nil, err
			}
			req.Message = msg

		case mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA):
			msg := &mysql.StmtSendLongDataPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yaml document into mysql StmtSendLongDataPacket")
				return nil, err
			}
			req.Message = msg
		}
		requests = append(requests, req)
	}

	mockSpec.MySQLRequests = requests

	// Decode the responses

	responses := []mysql.Response{}
	for i, v := range yamlSpec.Response {
		if v.Header == nil {
			return nil, fmt.Errorf("mysql response %d: %w", i, errPacketWithoutHeader)
		}
		resp := mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: v.Header,
				Meta:   v.Meta,
			},
		}

		switch v.Header.Type {
		// generic response
		case mysql.StatusToString(mysql.EOF):
			msg := &mysql.EOFPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql EOFPacket")
				return nil, err
			}
			resp.Message = msg

		case mysql.StatusToString(mysql.ERR):
			msg := &mysql.ERRPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql ERRPacket")
				return nil, err
			}
			resp.Message = msg

		case mysql.StatusToString(mysql.OK):
			msg := &mysql.OKPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql OKPacket")
				return nil, err
			}
			resp.Message = msg

		// connection phase
		case mysql.AuthStatusToString(mysql.HandshakeV10):
			msg := &mysql.HandshakeV10Packet{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql HandshakeV10Packet")
				return nil, err
			}
			resp.Message = msg

		case mysql.AuthStatusToString(mysql.AuthSwitchRequest):
			msg := &mysql.AuthSwitchRequestPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql AuthSwitchRequestPacket")
				return nil, err
			}
			resp.Message = msg

		case mysql.AuthStatusToString(mysql.AuthMoreData):
			msg := &mysql.AuthMoreDataPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql AuthMoreDataPacket")
				return nil, err
			}
			resp.Message = msg

		case mysql.AuthStatusToString(mysql.AuthNextFactor): // not supported yet
			msg := &mysql.AuthNextFactorPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql AuthNextFactorPacket")
				return nil, err
			}
			resp.Message = msg

		// command phase
		case mysql.COM_STMT_PREPARE_OK:
			msg := &mysql.StmtPrepareOkPacket{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql StmtPrepareOkPacket")
				return nil, err
			}
			resp.Message = msg

		case string(mysql.Text):
			msg := &mysql.TextResultSet{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql TextResultSet")
				return nil, err
			}
			resp.Message = msg

		case string(mysql.Binary):
			msg := &mysql.BinaryProtocolResultSet{}
			err := v.Message.Decode(msg)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mysql BinaryProtocolResultSet")
				return nil, err
			}
			resp.Message = msg
		}
		responses = append(responses, resp)
	}

	mockSpec.MySQLResponses = responses

	return &mockSpec, nil
}

func decodeMongoMessage(yamlSpec *models.MongoSpec, logger *zap.Logger) (*models.MockSpec, error) {
	mockSpec := models.MockSpec{
		Metadata: yamlSpec.Metadata,

		Created:          yamlSpec.CreatedAt,
		ReqTimestampMock: yamlSpec.ReqTimestampMock,
		ResTimestampMock: yamlSpec.ResTimestampMock,
	}

	// mongo request
	requests := []models.MongoRequest{}
	for i, v := range yamlSpec.Requests {
		if v.Header == nil {
			return nil, fmt.Errorf("mongo request %d: %w", i, errPacketWithoutHeader)
		}
		req := models.MongoRequest{
			Header:    v.Header,
			ReadDelay: v.ReadDelay,
		}
		// decode the yaml document to mongo request wiremessage
		switch v.Header.Opcode {
		case wiremessage.OpMsg:
			requestMessage := &models.MongoOpMessage{}
			err := v.Message.Decode(requestMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpMsg request wiremessage")
				return nil, err
			}
			req.Message = requestMessage
		case wiremessage.OpReply:
			requestMessage := &models.MongoOpReply{}
			err := v.Message.Decode(requestMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpReply request wiremessage")
				return nil, err
			}
			req.Message = requestMessage
		case wiremessage.OpQuery:
			requestMessage := &models.MongoOpQuery{}
			err := v.Message.Decode(requestMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpQuery request wiremessage")
				// return fmt.Errorf("failed to decode the mongo OpReply of mock with name: %s.  error: %s", doc.Name, err.Error())
				return nil, err
			}
			req.Message = requestMessage
		default:
		}
		requests = append(requests, req)
	}
	mockSpec.MongoRequests = requests

	// mongo response
	responses := []models.MongoResponse{}
	for i, v := range yamlSpec.Response {
		if v.Header == nil {
			return nil, fmt.Errorf("mongo response %d: %w", i, errPacketWithoutHeader)
		}
		resp := models.MongoResponse{
			Header:    v.Header,
			ReadDelay: v.ReadDelay,
		}
		// decode the yaml document to mongo response wiremessage
		switch v.Header.Opcode {
		case wiremessage.OpMsg:
			responseMessage := &models.MongoOpMessage{}
			err := v.Message.Decode(responseMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpMsg response wiremessage")
				// return fmt.Errorf("failed to decode the mongo OpMsg of mock with name: %s.  error: %s", doc.Name, err.Error())
				return nil, err
			}
			resp.Message = responseMessage
		case wiremessage.OpReply:
			responseMessage := &models.MongoOpReply{}
			err := v.Message.Decode(responseMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpMsg response wiremessage")
				return nil, err
			}
			resp.Message = responseMessage
		case wiremessage.OpQuery:
			responseMessage := &models.MongoOpQuery{}
			err := v.Message.Decode(responseMessage)
			if err != nil {
				utils.LogError(logger, err, "failed to unmarshal yml document into mongo OpMsg response wiremessage")
				// return fmt.Errorf("failed to decode the mongo OpMsg of mock with name: %s.  error: %s", doc.Name, err.Error())
				return nil, err
			}
			resp.Message = responseMessage
		default:
		}
		responses = append(responses, resp)
	}
	mockSpec.MongoResponses = responses
	return &mockSpec, nil
}

// decodePostgresV2Message decodes a postgres.Spec (YAML-friendly format) into a models.MockSpec
// by converting RequestYaml/ResponseYaml into concrete postgres.Request/Response with PacketBundles.
func decodePostgresV2Message(logger *zap.Logger, yamlSpec *postgres.Spec) (*models.MockSpec, error) {
	mockSpec := models.MockSpec{
		Metadata: yamlSpec.Metadata,

		Created:          yamlSpec.CreatedAt,
		ReqTimestampMock: yamlSpec.ReqTimestampMock,
		ResTimestampMock: yamlSpec.ResTimestampMock,
	}

	// Decode requests
	reqs := []postgres.Request{}
	for _, v := range yamlSpec.Requests {
		var bundle postgres.PacketBundle
		if err := v.Message.Decode(&bundle); err != nil {
			utils.LogError(logger, err, "failed to unmarshal yaml document into postgresV2 request PacketBundle")
			return nil, err
		}
		reqs = append(reqs, postgres.Request{PacketBundle: bundle})
	}
	mockSpec.PostgresRequestsV2 = reqs

	// Decode responses
	resps := []postgres.Response{}
	for _, v := range yamlSpec.Response {
		var bundle postgres.PacketBundle
		if err := v.Message.Decode(&bundle); err != nil {
			utils.LogError(logger, err, "failed to unmarshal yaml document into postgresV2 response PacketBundle")
			return nil, err
		}
		resps = append(resps, postgres.Response{PacketBundle: bundle})
	}
	mockSpec.PostgresResponsesV2 = resps
	return &mockSpec, nil
}

// DecodeMocksJSON is the JSON-native read companion to EncodeMockJSON: it
// unmarshals the json.RawMessage spec of each NetworkTrafficDocJSON directly
// into the concrete in-memory models (HTTPSchema, MongoSpec, mysql.Spec,
// ...). No yaml.Node, no DocToJSON, no gopkg.in/yaml.v3 involved.
//
// For the wire-message kinds (Mongo / MySQL / PostgresV2) the decoder mirrors
// the shape written by EncodeMockJSON: Messages are emitted as JSON-native
// concrete types so unmarshal into `interface{}` yields a map — we recover
// the typed Message by dispatching on Header.Opcode / Header.Type.
func DecodeMocksJSON(docs []*yaml.NetworkTrafficDocJSON, logger *zap.Logger) ([]*models.Mock, error) {
	return decodeMocksJSON(docs, logger, false)
}

// decodeMocksJSON is DecodeMocksJSON for a read or a rewrite (see decodeMocks).
func decodeMocksJSON(docs []*yaml.NetworkTrafficDocJSON, logger *zap.Logger, rewrite bool) ([]*models.Mock, error) {
	mocks := make([]*models.Mock, 0, len(docs))
	for _, m := range docs {
		// A fault on a call of any kind but HTTP and gRPC, skipped and named, the way
		// DecodeMocks skips it.
		if !models.EnactsFaults(m.Kind) {
			faulted := models.Mock{Name: m.Name, Kind: m.Kind, Spec: models.MockSpec{Fault: jsonSpecFault(m.Spec)}}
			if !faultSupported(&faulted, logger, rewrite) {
				continue
			}
		}
		// Skip enterprise-only kinds the way DecodeMocks does.
		if strings.Count(string(m.Kind), "-") > 0 {
			logger.Debug("This dependency does not belong to open source version, will be skipped", zap.String("mock kind:", string(m.Kind)))
			continue
		}

		mock := models.Mock{
			Version:      m.Version,
			Name:         m.Name,
			Kind:         m.Kind,
			Noise:        m.Noise.ValueNoise(),
			ConnectionID: m.ConnectionID,
			Start:        m.Start,
			Origin:       m.Origin,
		}

		switch m.Kind {
		case models.HTTP, models.HTTPFault:
			var s models.HTTPSchema
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal http mock %q: %w", m.Name, err)
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				HTTPReq:          &s.Request,
				HTTPResp:         &s.Response,
				Created:          s.Created,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
				Fault:            s.Fault,
			}
			mock.Kind = models.HTTP
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.DNS:
			var s models.DNSSchema
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal dns mock %q: %w", m.Name, err)
			}
			metadata := s.Metadata
			if metadata == nil {
				metadata = map[string]string{}
			}
			mock.Spec = models.MockSpec{
				Metadata:         metadata,
				DNSReq:           &s.Request,
				DNSResp:          &s.Response,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
		case models.GRPC_EXPORT, models.GRPCFault:
			var s models.GrpcSpec
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal grpc mock %q: %w", m.Name, err)
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				GRPCReq:          &s.GrpcReq,
				GRPCResp:         &s.GrpcResp,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
				Fault:            s.Fault,
			}
			mock.Kind = models.GRPC_EXPORT
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.GENERIC:
			var s models.GenericSchema
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal generic mock %q: %w", m.Name, err)
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				GenericRequests:  s.GenericRequests,
				GenericResponses: s.GenericResponses,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
		case models.HTTP2, models.HTTP2Fault:
			var s models.HTTP2Schema
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal http2 mock %q: %w", m.Name, err)
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				HTTP2Req:         &s.Request,
				HTTP2Resp:        &s.Response,
				Created:          s.Created,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
				Fault:            s.Fault,
			}
			mock.Kind = models.HTTP2
			if !faultKindSupported(m.Kind, &mock, logger, rewrite) {
				continue
			}
		case models.PostgresV2:
			type pgRequest struct {
				Meta         map[string]string     `json:"meta,omitempty"`
				PacketBundle postgres.PacketBundle `json:"packet_bundle"`
			}
			type pgResponse struct {
				Meta         map[string]string     `json:"meta,omitempty"`
				PacketBundle postgres.PacketBundle `json:"packet_bundle"`
			}
			type pgSpec struct {
				Metadata         map[string]string `json:"metadata"`
				Requests         []pgRequest       `json:"requests"`
				Response         []pgResponse      `json:"responses"`
				CreatedAt        int64             `json:"created,omitempty"`
				ReqTimestampMock time.Time         `json:"reqTimestampMock,omitempty"`
				ResTimestampMock time.Time         `json:"resTimestampMock,omitempty"`
			}
			var s pgSpec
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal postgresV2 mock %q: %w", m.Name, err)
			}
			reqs := make([]postgres.Request, 0, len(s.Requests))
			for _, r := range s.Requests {
				reqs = append(reqs, postgres.Request{PacketBundle: r.PacketBundle})
			}
			resps := make([]postgres.Response, 0, len(s.Response))
			for _, r := range s.Response {
				resps = append(resps, postgres.Response{PacketBundle: r.PacketBundle})
			}
			mock.Spec = models.MockSpec{
				Metadata:            s.Metadata,
				Created:             s.CreatedAt,
				PostgresRequestsV2:  reqs,
				PostgresResponsesV2: resps,
				ReqTimestampMock:    s.ReqTimestampMock,
				ResTimestampMock:    s.ResTimestampMock,
			}
		case models.Mongo:
			// Mongo: Message is interface{} — json.Unmarshal puts a
			// map[string]interface{} there. We dispatch on
			// Header.Opcode to recover the typed message, mirroring
			// what decodeMongoMessage does on the YAML path.
			type mgSpec struct {
				Metadata         map[string]string      `json:"metadata"`
				Requests         []models.MongoRequest  `json:"requests"`
				Response         []models.MongoResponse `json:"responses"`
				CreatedAt        int64                  `json:"created,omitempty"`
				ReqTimestampMock time.Time              `json:"reqTimestampMock,omitempty"`
				ResTimestampMock time.Time              `json:"resTimestampMock,omitempty"`
			}
			var s mgSpec
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal mongo mock %q: %w", m.Name, err)
			}
			// Re-type each Message from generic map into the
			// concrete MongoOp* struct based on the opcode.
			for i := range s.Requests {
				typed, err := retypeMongoMessage(s.Requests[i].Header, s.Requests[i].Message)
				if err != nil {
					return nil, fmt.Errorf("failed to retype mongo request message in %q: %w", m.Name, err)
				}
				s.Requests[i].Message = typed
			}
			for i := range s.Response {
				typed, err := retypeMongoMessage(s.Response[i].Header, s.Response[i].Message)
				if err != nil {
					return nil, fmt.Errorf("failed to retype mongo response message in %q: %w", m.Name, err)
				}
				s.Response[i].Message = typed
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				Created:          s.CreatedAt,
				MongoRequests:    s.Requests,
				MongoResponses:   s.Response,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
		case models.MySQL:
			type mySpec struct {
				Metadata         map[string]string `json:"metadata"`
				Requests         []mysql.Request   `json:"requests"`
				Response         []mysql.Response  `json:"responses"`
				CreatedAt        int64             `json:"created,omitempty"`
				ReqTimestampMock time.Time         `json:"reqTimestampMock,omitempty"`
				ResTimestampMock time.Time         `json:"resTimestampMock,omitempty"`
			}
			// UseNumber, not a plain Unmarshal. mysql.Request.Message is
			// an interface{}, so this first pass lands every packet body
			// in a map[string]any — and encoding/json's reflective default
			// puts every number in there as float64. retypeMySQL* then
			// re-marshals that map and unmarshals it into the concrete
			// packet type, so anything float64 cannot represent is already
			// gone before ColumnEntry.UnmarshalJSON ever runs.
			//
			// A BIGINT UNSIGNED column is the case that breaks:
			// 18446744073709551615 comes back as 1.8446744073709552e+19 and
			// re-marshals as 18446744073709552000 — a literal that is now
			// larger than MaxUint64, so no amount of care downstream can
			// recover it. json.Number keeps the original text through the
			// intermediate hop and re-marshals verbatim.
			var s mySpec
			dec := json.NewDecoder(bytes.NewReader(m.Spec))
			dec.UseNumber()
			if err := dec.Decode(&s); err != nil {
				return nil, fmt.Errorf("failed to unmarshal mysql mock %q: %w", m.Name, err)
			}
			// Decode stops at the first complete value; json.Unmarshal
			// rejects anything after it. Keep the stricter behaviour, so a
			// truncated or concatenated spec still fails loudly instead of
			// half-parsing into a mock with silently missing packets.
			if dec.More() {
				return nil, fmt.Errorf("failed to unmarshal mysql mock %q: unexpected trailing content after spec", m.Name)
			}
			for i := range s.Requests {
				typed, err := retypeMySQLRequest(s.Requests[i].Header, s.Requests[i].Message)
				if err != nil {
					return nil, fmt.Errorf("failed to retype mysql request message in %q: %w", m.Name, err)
				}
				s.Requests[i].Message = typed
			}
			for i := range s.Response {
				typed, err := retypeMySQLResponse(s.Response[i].Header, s.Response[i].Message)
				if err != nil {
					return nil, fmt.Errorf("failed to retype mysql response message in %q: %w", m.Name, err)
				}
				s.Response[i].Message = typed
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				Created:          s.CreatedAt,
				MySQLRequests:    s.Requests,
				MySQLResponses:   s.Response,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
		case models.PostgresV3:
			// Mirror of the YAML path's PostgresV3 case (see DecodeMocks),
			// using json tags. PostgresV3Spec has json tags on every
			// sub-pointer so encoding/json can reconstruct the
			// discriminated union directly. Both nil-spec and
			// Type/sub-pointer mismatches are hard rejects so a corrupt
			// record cannot round-trip through disk and NPE at replay.
			type pgV3Spec struct {
				Metadata         map[string]string      `json:"metadata,omitempty"`
				PostgresV3       *models.PostgresV3Spec `json:"postgresV3"`
				ReqTimestampMock time.Time              `json:"reqTimestampMock,omitempty"`
				ResTimestampMock time.Time              `json:"resTimestampMock,omitempty"`
			}
			var s pgV3Spec
			if err := json.Unmarshal(m.Spec, &s); err != nil {
				utils.LogError(logger, err, "failed to unmarshal PostgresV3 json",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("next_step", nextStepPostgresV3Decode))
				return nil, err
			}
			if s.PostgresV3 == nil {
				utils.LogError(logger, errPostgresV3NilPayload, "PostgresV3 json block missing typed payload",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("next_step", nextStepPostgresV3NilPayload))
				return nil, errPostgresV3NilPayload
			}
			if err := validatePostgresV3Spec(s.PostgresV3); err != nil {
				utils.LogError(logger, err, "PostgresV3 json block has inconsistent sub-spec",
					zap.String("mock_name", m.Name),
					zap.String("mock_kind", string(m.Kind)),
					zap.String("postgres_v3_type", s.PostgresV3.Type),
					zap.String("next_step", nextStepPostgresV3NilPayload))
				return nil, err
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				PostgresV3:       s.PostgresV3,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
		case models.ConnectionFailure:
			s, err := decodeConnFailureJSON(m.Spec)
			if err != nil {
				skipConnFailure(logger, m.Name, err, rewrite)
				continue
			}
			mock.Spec = connFailureSpecOf(s)
			if !connFailureSupported(&mock, logger, rewrite) {
				continue
			}
		default:
			logger.Debug("skipping unsupported mock kind on JSON read", zap.String("kind", string(m.Kind)))
			continue
		}
		// Restore kind-agnostic schema-noise carried on the doc envelope (the
		// per-kind switch above replaced mock.Spec wholesale). Uniform across
		// parsers — HTTP included. Sourced from the unified noise.req block.
		if rb := yaml.ResolveReqBodyNoise(m.Noise); len(rb) > 0 {
			mock.Spec.ReqBodyNoise = rb
		}
		mock.Spec.Async = m.Async                 // kind-agnostic async block off the doc envelope
		mock.Spec.Variables = m.Variables.Clone() // kind-agnostic, like async
		mock.Spec.Clocks = maps.Clone(m.Clocks)   // kind-agnostic, like variables
		mock.Spec.Authored = m.Authored.Clone()   // kind-agnostic, like clocks
		mocks = append(mocks, &mock)
	}
	return mocks, nil
}

// retypeMongoMessage re-marshals the already-decoded generic map into the
// concrete MongoOp* struct implied by the opcode. This is cheap: one
// json.Marshal + one json.Unmarshal on a small struct.
func retypeMongoMessage(header *models.MongoHeader, raw interface{}) (interface{}, error) {
	if raw == nil || header == nil {
		return raw, nil
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	switch header.Opcode {
	case wiremessage.OpMsg:
		v := &models.MongoOpMessage{}
		if err := json.Unmarshal(buf, v); err != nil {
			return nil, err
		}
		return v, nil
	case wiremessage.OpReply:
		v := &models.MongoOpReply{}
		if err := json.Unmarshal(buf, v); err != nil {
			return nil, err
		}
		return v, nil
	case wiremessage.OpQuery:
		v := &models.MongoOpQuery{}
		if err := json.Unmarshal(buf, v); err != nil {
			return nil, err
		}
		return v, nil
	default:
		return raw, nil
	}
}

// retypeMySQLRequest / retypeMySQLResponse mirror decodeMySQLMessage: they
// select the concrete packet struct based on PacketInfo.Type and re-unmarshal
// the already-decoded generic map into it.
func retypeMySQLRequest(header *mysql.PacketInfo, raw interface{}) (interface{}, error) {
	if raw == nil || header == nil {
		return raw, nil
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var target interface{}
	switch header.Type {
	case mysql.SSLRequest:
		target = &mysql.SSLRequestPacket{}
	case mysql.HandshakeResponse41:
		target = &mysql.HandshakeResponse41Packet{}
	case mysql.CachingSha2PasswordToString(mysql.RequestPublicKey),
		mysql.EncryptedPassword,
		mysql.PlainPassword:
		var s string
		if err := json.Unmarshal(buf, &s); err != nil {
			return nil, err
		}
		return s, nil
	case mysql.CommandStatusToString(mysql.COM_QUIT):
		target = &mysql.QuitPacket{}
	case mysql.CommandStatusToString(mysql.COM_INIT_DB):
		target = &mysql.InitDBPacket{}
	case mysql.CommandStatusToString(mysql.COM_STATISTICS):
		target = &mysql.StatisticsPacket{}
	case mysql.CommandStatusToString(mysql.COM_DEBUG):
		target = &mysql.DebugPacket{}
	case mysql.CommandStatusToString(mysql.COM_PING):
		target = &mysql.PingPacket{}
	case mysql.CommandStatusToString(mysql.COM_CHANGE_USER):
		target = &mysql.ChangeUserPacket{}
	case mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION):
		target = &mysql.ResetConnectionPacket{}
	case mysql.CommandStatusToString(mysql.COM_QUERY):
		target = &mysql.QueryPacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_PREPARE):
		target = &mysql.StmtPreparePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE):
		target = &mysql.StmtExecutePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_CLOSE):
		target = &mysql.StmtClosePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_RESET):
		target = &mysql.StmtResetPacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA):
		target = &mysql.StmtSendLongDataPacket{}
	default:
		return raw, nil
	}
	if err := json.Unmarshal(buf, target); err != nil {
		return nil, err
	}
	return target, nil
}

func retypeMySQLResponse(header *mysql.PacketInfo, raw interface{}) (interface{}, error) {
	if raw == nil || header == nil {
		return raw, nil
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var target interface{}
	switch header.Type {
	case mysql.StatusToString(mysql.EOF):
		target = &mysql.EOFPacket{}
	case mysql.StatusToString(mysql.ERR):
		target = &mysql.ERRPacket{}
	case mysql.StatusToString(mysql.OK):
		target = &mysql.OKPacket{}
	case mysql.AuthStatusToString(mysql.HandshakeV10):
		target = &mysql.HandshakeV10Packet{}
	case mysql.AuthStatusToString(mysql.AuthSwitchRequest):
		target = &mysql.AuthSwitchRequestPacket{}
	case mysql.AuthStatusToString(mysql.AuthMoreData):
		target = &mysql.AuthMoreDataPacket{}
	case mysql.AuthStatusToString(mysql.AuthNextFactor):
		target = &mysql.AuthNextFactorPacket{}
	case mysql.COM_STMT_PREPARE_OK:
		target = &mysql.StmtPrepareOkPacket{}
	case string(mysql.Text):
		target = &mysql.TextResultSet{}
	case string(mysql.Binary):
		target = &mysql.BinaryProtocolResultSet{}
	default:
		return raw, nil
	}
	if err := json.Unmarshal(buf, target); err != nil {
		return nil, err
	}
	return target, nil
}

// sanitizeYAMLStringNodes walks a yaml.Node tree and rewrites any
// string scalar whose plain/auto styling would render as a literal
// block scalar (`|N-`) that yaml.v3 v3.0.1's parser then refuses on
// re-read inside a sequence context. The rewrite preserves the value
// byte-for-byte but switches to DoubleQuotedStyle, which escapes \t /
// \n / leading whitespace as C-style sequences and round-trips
// reliably regardless of nesting depth.
//
// We only touch nodes that the encoder actually picked the unsafe
// style for — explicitly tagged scalars (!!binary, !!timestamp, etc.)
// and already-quoted scalars are left alone, so this is a no-op for
// values the schema-side MarshalYAML methods (PostgresV3Cell and the
// like) already handled.
func sanitizeYAMLStringNodes(node *yamlLib.Node) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yamlLib.DocumentNode, yamlLib.SequenceNode, yamlLib.MappingNode:
		for _, child := range node.Content {
			sanitizeYAMLStringNodes(child)
		}
	case yamlLib.ScalarNode:
		// Only intervene on plain or auto-styled string scalars.
		// Anything with an explicit non-string tag (!!binary, !!int,
		// !!timestamp, etc.) is the encoder's decision and not a
		// safe-style candidate.
		if node.Tag != "" && node.Tag != "!!str" {
			return
		}
		if node.Style == yamlLib.DoubleQuotedStyle || node.Style == yamlLib.SingleQuotedStyle {
			return
		}
		if models.StringNeedsDoubleQuoted(node.Value) {
			node.Style = yamlLib.DoubleQuotedStyle
		}
	}
}
