package models

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv3 "gopkg.in/yaml.v3"
)

// A recorded call's messages that carry the order they crossed in
// (Interleaved) say, for each answer, how many request messages came before
// it (AnswersAfter): the order a replay keeps.
func TestInterleavedAndAnswersAfter(t *testing.T) {
	msg := func(seq uint32) GrpcLengthPrefixedMessage { return GrpcLengthPrefixedMessage{Seq: seq} }
	req, resp := &GrpcReq{}, &GrpcResp{}
	req.SetMessages([]GrpcLengthPrefixedMessage{msg(1), msg(3), msg(4)})
	resp.SetMessages([]GrpcLengthPrefixedMessage{msg(2), msg(5)})
	if !Interleaved(req, resp) {
		t.Fatal("a call every message of which carries its place is not interleaved")
	}
	if got := AnswersAfter(req, resp); !reflect.DeepEqual(got, []int{1, 3}) {
		t.Fatalf("AnswersAfter = %v, want [1 3]", got)
	}
	resp.SetMessages([]GrpcLengthPrefixedMessage{msg(2), msg(0)})
	if Interleaved(req, resp) {
		t.Fatal("a call with a message that carries no place is interleaved")
	}
	if Interleaved(nil, resp) || Interleaved(req, nil) {
		t.Fatal("a call with no request or no answer is interleaved")
	}
}

// Seq is added, never required: a message written before it reads as one
// with no place (0), and a message with no place writes no seq at all, in
// YAML and JSON (api-server checks BSON), so a recording without interleaving is byte for byte
// what it was.
func TestSeqIsAbsentFromAMessageWithoutOne(t *testing.T) {
	m := GrpcLengthPrefixedMessage{CompressionFlag: 0, MessageLength: 2, DecodedData: "1: 1"}
	y, err := yamlv3.Marshal(m)
	require.NoError(t, err)
	j, err := json.Marshal(m)
	require.NoError(t, err)
	assert.NotContains(t, string(y), "seq")
	assert.NotContains(t, string(j), "seq")

	var old GrpcLengthPrefixedMessage
	require.NoError(t, yamlv3.Unmarshal([]byte("compression_flag: 0\nmessage_length: 2\ndecoded_data: \"1: 1\"\n"), &old))
	assert.Equal(t, m, old)

	m.Seq = 3
	y, _ = yamlv3.Marshal(m)
	var back GrpcLengthPrefixedMessage
	require.NoError(t, yamlv3.Unmarshal(y, &back))
	assert.Equal(t, uint32(3), back.Seq)
}

func TestAnswersAfterOfNoCall(t *testing.T) {
	if got := AnswersAfter(nil, nil); got != nil {
		t.Fatalf("AnswersAfter(nil, nil) = %v", got)
	}
}
