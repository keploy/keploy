// Package postgres tests pin the on-disk shapes of the Postgres mock
// types: mockdb persists Spec/Request/Response as YAML and gob, so a
// renamed json/yaml tag (or a dropped field) silently breaks previously
// recorded mocks. The gob wire names themselves are pinned by
// pkg/models/gob_register_test.go; this file pins the tags.
package postgres

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestSpecJSONKeys pins the JSON field names mockdb and the agent wire
// rely on, omitempty behaviour included.
func TestSpecJSONKeys(t *testing.T) {
	spec := Spec{
		Metadata:  map[string]string{"type": "config"},
		Requests:  []RequestYaml{{Meta: map[string]string{"version": "v2"}}},
		Response:  []ResponseYaml{{Meta: map[string]string{"version": "v2"}}},
		CreatedAt: 1700000000,
	}
	out, err := json.Marshal(spec)
	require.NoError(t, err)
	for _, key := range []string{`"metadata"`, `"requests"`, `"responses"`, `"created"`} {
		assert.Contains(t, string(out), key)
	}
	// Pinned as-is: `created` has no json omitempty and omitempty never
	// omits a zero time.Time, so both keys are always emitted in JSON
	// (YAML omits `created` at zero via its own omitempty).
	assert.Contains(t, string(out), "reqTimestampMock")
	assert.Contains(t, string(out), "resTimestampMock")

	empty, err := json.Marshal(Spec{})
	require.NoError(t, err)
	assert.Contains(t, string(empty), `"created":0`)
}

// TestPacketJSONKeys pins the packet wire names (packet_bundle,
// packet_type, payload_length, packet_id) replay and mockdb decode by.
func TestPacketJSONKeys(t *testing.T) {
	req := Request{PacketBundle: PacketBundle{Packets: []Packet{{
		Header:  &PacketInfo{Header: &Header{PayloadLength: 42, PacketID: "packet-1"}, Type: "Q"},
		Message: "SELECT 1",
		Meta:    map[string]string{"statement": "simple"},
	}}}}
	out, err := json.Marshal(req)
	require.NoError(t, err)
	for _, key := range []string{`"packet_bundle"`, `"packets"`, `"header"`, `"packet_type"`, `"payload_length"`, `"packet_id"`, `"message"`, `"meta"`} {
		assert.Contains(t, string(out), key)
	}

	var decoded Request
	require.NoError(t, json.Unmarshal(out, &decoded))
	require.Len(t, decoded.Packets, 1)
	require.NotNil(t, decoded.Packets[0].Header)
	assert.Equal(t, "Q", decoded.Packets[0].Header.Type)
	require.NotNil(t, decoded.Packets[0].Header.Header)
	assert.Equal(t, uint32(42), decoded.Packets[0].Header.Header.PayloadLength)
	assert.Equal(t, "packet-1", decoded.Packets[0].Header.Header.PacketID)
}

// TestPacketYAMLKeys pins the packet wire names in YAML. Recorded mocks hold the
// part from packets down.
func TestPacketYAMLKeys(t *testing.T) {
	resp := Response{Payload: "SELECT 1;", PacketBundle: PacketBundle{Packets: []Packet{{
		Header:  &PacketInfo{Header: &Header{PayloadLength: 42, PacketID: "packet-1"}, Type: "Q"},
		Message: "SELECT 1",
		Meta:    map[string]string{"statement": "simple"},
	}}}}
	const want = `packet_bundle:
    packets:
        - header:
            header:
                payload_length: 42
                packet_id: packet-1
            packet_type: Q
          message: SELECT 1
          meta:
            statement: simple
payload: SELECT 1;
`
	out, err := yaml.Marshal(resp)
	require.NoError(t, err)
	assert.Equal(t, want, string(out))

	var decoded Response
	require.NoError(t, yaml.Unmarshal([]byte(want), &decoded))
	assert.Equal(t, resp, decoded)
}

// TestSpecYAMLRoundTrip pins the YAML names (message: nodes for the raw
// frontend/backend messages) and that a marshal/unmarshal cycle is stable.
func TestSpecYAMLRoundTrip(t *testing.T) {
	spec := Spec{
		Metadata: map[string]string{"type": "config"},
		Requests: []RequestYaml{{
			Meta:    map[string]string{"version": "v2"},
			Message: yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"},
		}},
		CreatedAt: 1700000000,
	}
	out, err := yaml.Marshal(spec)
	require.NoError(t, err)
	for _, key := range []string{"metadata:", "requests:", "meta:", "message:", "created:"} {
		assert.Contains(t, string(out), key)
	}
	assert.True(t, strings.Contains(string(out), "type: config"), "metadata values survive")

	var decoded Spec
	require.NoError(t, yaml.Unmarshal(out, &decoded))
	assert.Equal(t, spec.Metadata, decoded.Metadata)
	assert.Equal(t, spec.CreatedAt, decoded.CreatedAt)
	require.Len(t, decoded.Requests, 1)
	assert.Equal(t, "v2", decoded.Requests[0].Meta["version"])

	// Re-marshalling the decoded value is byte-stable (no tag drift).
	var buf bytes.Buffer
	require.NoError(t, yaml.NewEncoder(&buf).Encode(&decoded))
	assert.Equal(t, string(out), buf.String())
}

// TestResponsePayloadOmitEmpty pins Payload's omitempty: a response
// built only from packets carries no payload key.
func TestResponsePayloadOmitEmpty(t *testing.T) {
	out, err := json.Marshal(Response{PacketBundle: PacketBundle{Packets: []Packet{{Message: "RowDescription"}}}})
	require.NoError(t, err)
	assert.NotContains(t, string(out), `"payload"`)

	withPayload, err := json.Marshal(Response{Payload: "SELECT 1;"})
	require.NoError(t, err)
	assert.Contains(t, string(withPayload), `"payload":"SELECT 1;"`)
}
