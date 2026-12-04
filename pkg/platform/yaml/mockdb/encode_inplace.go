package mockdb

import (
	"bytes"
	"fmt"
	"maps"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	yamlLib "gopkg.in/yaml.v3"
)

// encode_inplace.go writes a mock to a YAML file in one pass.
//
// EncodeMock builds a yaml.NetworkTrafficDoc whose spec is a yaml.Node, and
// yaml.v3 builds a Node by marshaling the value to text and parsing that text
// back (Node.Encode). A MySQL mock pays that for every wire message first
// (mysql.RequestYaml and ResponseYaml carry theirs as Nodes), then once more
// for the spec that holds them, and the file's encoder then emits the node:
// the text of a message was made three times and parsed twice. That made the
// recording CLI persist the production shape's ~20 KB MySQL mocks at ~300 a
// second on a busy host, against the agent's ~1,000: its queue overflowed and
// mocks were lost (the mysql-capture-starved lane, F7). Marshaled in place,
// the same bytes are written in one pass (TestEncodeMockInPlaceWritesWhatEncodeMockWrites).
//
// The kinds whose spec needs its nodes (Mongo's and Postgres v2's wire
// messages, Postgres v3's sanitized strings) and every kind a MockYAMLMapper
// owns go through EncodeMock as before.

// inPlaceDoc is yaml.NetworkTrafficDoc with the spec marshaled in place: the
// same keys, in the same order.
type inPlaceDoc struct {
	Version      models.Version      `yaml:"version"`
	Kind         models.Kind         `yaml:"kind"`
	Name         string              `yaml:"name"`
	Spec         any                 `yaml:"spec"`
	Async        *models.AsyncMeta   `yaml:"async,omitempty"`
	Noise        *yaml.DocNoise      `yaml:"noise,omitempty"`
	Redacted     []string            `yaml:"redacted,omitempty"`
	LastUpdated  *models.LastUpdated `yaml:"last_updated,omitempty"`
	Curl         string              `yaml:"curl,omitempty"`
	ConnectionID string              `yaml:"connectionId,omitempty"`

	Variables models.MockVariables          `yaml:"variables,omitempty"`
	Clocks    map[string]models.ClockOffset `yaml:"clocks,omitempty"`
	Authored  *models.Authored              `yaml:"authored,omitempty"`
	Origin    *models.Origin                `yaml:"origin,omitempty"`
}

// mysqlPacketInPlace is mysql.RequestYaml (and ResponseYaml, the same shape)
// with its wire message marshaled in place.
type mysqlPacketInPlace struct {
	Header  *mysql.PacketInfo `yaml:"header"`
	Meta    map[string]string `yaml:"meta,omitempty"`
	Message any               `yaml:"message"`
}

// mysqlSpecInPlace is mysql.Spec with its packets marshaled in place. Its keys
// are mysql.Spec's: the timestamps have no yaml tag there, so yaml.v3 names
// them after the lowercased field.
type mysqlSpecInPlace struct {
	Metadata         map[string]string    `yaml:"metadata"`
	Requests         []mysqlPacketInPlace `yaml:"requests"`
	Response         []mysqlPacketInPlace `yaml:"responses"`
	CreatedAt        int64                `yaml:"created,omitempty"`
	ReqTimestampMock time.Time            `yaml:"reqtimestampmock"`
	ResTimestampMock time.Time            `yaml:"restimestampmock"`
}

// encodeMockInPlace is what EncodeMock encodes mock to, as a value the YAML
// encoder marshals in one pass; false (with nil error) for a kind it leaves to
// EncodeMock. A malformed spec returns a non-nil error rather than panicking.
func encodeMockInPlace(mock *models.Mock) (any, bool, error) {
	if err := mock.ValidateSpec(); err != nil {
		return nil, false, err
	}
	if err := faultDropped(mock); err != nil {
		return nil, false, err
	}
	if hasMapperForKind(mock.Kind) {
		return nil, false, nil
	}
	doc := inPlaceDoc{
		Version:      mock.Version,
		Kind:         mock.DiskKind(),
		Name:         mock.Name,
		ConnectionID: mock.ConnectionID,
		Async:        mock.Spec.Async,
		Noise:        yaml.NewDocNoise(mock.Noise, mock.Spec.ReqBodyNoise),
		Redacted:     mock.RedactedList(),
		Variables:    mock.Spec.Variables.Persisted(),
		Clocks:       maps.Clone(mock.Spec.Clocks),
		Authored:     mock.Spec.Authored.Clone(),
		Origin:       mock.Origin.Persisted(),
	}
	switch mock.Kind {
	case models.MySQL:
		spec := mysqlSpecInPlace{
			Metadata:         mock.Spec.Metadata,
			Requests:         make([]mysqlPacketInPlace, 0, len(mock.Spec.MySQLRequests)),
			Response:         make([]mysqlPacketInPlace, 0, len(mock.Spec.MySQLResponses)),
			CreatedAt:        mock.Spec.Created,
			ReqTimestampMock: mock.Spec.ReqTimestampMock,
			ResTimestampMock: mock.Spec.ResTimestampMock,
		}
		for _, v := range mock.Spec.MySQLRequests {
			spec.Requests = append(spec.Requests, mysqlPacketInPlace{Header: v.Header, Meta: v.Meta, Message: v.Message})
		}
		for _, v := range mock.Spec.MySQLResponses {
			spec.Response = append(spec.Response, mysqlPacketInPlace{Header: v.Header, Meta: v.Meta, Message: v.Message})
		}
		doc.Spec = spec
	case models.HTTP:
		spec, err := httpSpecOf(mock)
		if err != nil {
			return nil, false, err
		}
		doc.Spec = spec
	case models.DNS:
		doc.Spec = dnsSpecOf(mock)
	case models.GENERIC:
		doc.Spec = genericSpecOf(mock)
	case models.GRPC_EXPORT:
		spec, err := grpcSpecOf(mock)
		if err != nil {
			return nil, false, err
		}
		doc.Spec = spec
	case models.HTTP2:
		spec, err := http2SpecOf(mock)
		if err != nil {
			return nil, false, err
		}
		doc.Spec = spec
	default:
		return nil, false, nil
	}
	return &doc, true, nil
}

// The specs EncodeMock, EncodeMockJSON, and encodeMockInPlace write, built once.

func httpSpecOf(mock *models.Mock) (models.HTTPSchema, error) {
	if mock == nil {
		return models.HTTPSchema{}, fmt.Errorf("%w: mock is nil", models.ErrMockMalformed)
	}
	if mock.Spec.HTTPReq == nil {
		return models.HTTPSchema{}, fmt.Errorf("%w: %s mock %q has nil Spec.HTTPReq", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	if mock.Spec.HTTPResp == nil {
		return models.HTTPSchema{}, fmt.Errorf("%w: %s mock %q has nil Spec.HTTPResp", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	return models.HTTPSchema{
		Metadata:         mock.Spec.Metadata,
		Request:          *mock.Spec.HTTPReq,
		Response:         *mock.Spec.HTTPResp,
		Created:          mock.Spec.Created,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
		Fault:            mock.Spec.Fault,
	}, nil
}

func dnsSpecOf(mock *models.Mock) models.DNSSchema {
	if mock == nil {
		return models.DNSSchema{}
	}
	var req models.DNSReq
	if mock.Spec.DNSReq != nil {
		req = *mock.Spec.DNSReq
	}
	var resp models.DNSResp
	if mock.Spec.DNSResp != nil {
		resp = *mock.Spec.DNSResp
	}
	return models.DNSSchema{
		Metadata:         mock.Spec.Metadata,
		Request:          req,
		Response:         resp,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
	}
}

func genericSpecOf(mock *models.Mock) models.GenericSchema {
	if mock == nil {
		return models.GenericSchema{}
	}
	return models.GenericSchema{
		Metadata:         mock.Spec.Metadata,
		GenericRequests:  mock.Spec.GenericRequests,
		GenericResponses: mock.Spec.GenericResponses,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
	}
}

func grpcSpecOf(mock *models.Mock) (models.GrpcSpec, error) {
	if mock == nil {
		return models.GrpcSpec{}, fmt.Errorf("%w: mock is nil", models.ErrMockMalformed)
	}
	if mock.Spec.GRPCReq == nil {
		return models.GrpcSpec{}, fmt.Errorf("%w: %s mock %q has nil Spec.GRPCReq", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	if mock.Spec.GRPCResp == nil {
		return models.GrpcSpec{}, fmt.Errorf("%w: %s mock %q has nil Spec.GRPCResp", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	return models.GrpcSpec{
		Metadata:         mock.Spec.Metadata,
		GrpcReq:          *mock.Spec.GRPCReq,
		GrpcResp:         *mock.Spec.GRPCResp,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
		Fault:            mock.Spec.Fault,
	}, nil
}

func http2SpecOf(mock *models.Mock) (models.HTTP2Schema, error) {
	if mock == nil {
		return models.HTTP2Schema{}, fmt.Errorf("%w: mock is nil", models.ErrMockMalformed)
	}
	if mock.Spec.HTTP2Req == nil {
		return models.HTTP2Schema{}, fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Req", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	if mock.Spec.HTTP2Resp == nil {
		return models.HTTP2Schema{}, fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Resp", models.ErrMockMalformed, mock.Kind, mock.Name)
	}
	return models.HTTP2Schema{
		Metadata:         mock.Spec.Metadata,
		Request:          *mock.Spec.HTTP2Req,
		Response:         *mock.Spec.HTTP2Resp,
		Created:          mock.Spec.Created,
		ReqTimestampMock: mock.Spec.ReqTimestampMock,
		ResTimestampMock: mock.Spec.ResTimestampMock,
		Fault:            mock.Spec.Fault,
	}, nil
}

// encodeYAMLDoc marshals v into buf as one YAML document. yaml.v3 panics on a
// value it cannot marshal (a channel, a func) rather than failing: that is
// this mock's payload fault, an error, not the end of the recording.
func encodeYAMLDoc(buf *bytes.Buffer, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("yaml: %v", r)
		}
	}()
	enc := yamlLib.NewEncoder(buf)
	if err := enc.Encode(v); err != nil {
		_ = enc.Close()
		return err
	}
	return enc.Close()
}

// docBuffers are the buffers InsertMock makes a document in: one per mock
// written at a time, not one allocated per mock.
var docBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// docBufferKeep is the largest buffer kept for the next mock: a rare
// multi-MB result is not held for the rest of the recording.
const docBufferKeep = 1 << 20

func getDocBuffer() *bytes.Buffer {
	b := docBuffers.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putDocBuffer(b *bytes.Buffer) {
	if b.Cap() <= docBufferKeep {
		docBuffers.Put(b)
	}
}
