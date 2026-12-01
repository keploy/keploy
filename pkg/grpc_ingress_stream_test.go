package pkg

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/protobuf/encoding/protowire"
)

// user is message User { int32 id = 1; string name = 2; }.
func user(id int, name string) []byte {
	var m []byte
	m = protowire.AppendTag(m, 1, protowire.VarintType)
	m = protowire.AppendVarint(m, uint64(id))
	m = protowire.AppendTag(m, 2, protowire.BytesType)
	return protowire.AppendString(m, name)
}

// ingressCall is one gRPC call as the proxy-mode ingress reads it: each
// side's DATA frames as given (a frame may hold several messages, or part of
// one), with the side's grpc-encoding. It returns the call the stream
// manager completes.
type ingressCall struct {
	reqEncoding, respEncoding string
	reqFrames, respFrames     [][]byte
}

func (c ingressCall) complete(t *testing.T) *HTTP2Stream {
	t.Helper()
	sm := NewStreamManager(zap.NewNop())
	at := time.Unix(100, 0).UTC()
	req := []hpack.HeaderField{
		{Name: ":method", Value: "POST"},
		{Name: ":scheme", Value: "http"},
		{Name: ":path", Value: "/user.UserService/Call"},
		{Name: ":authority", Value: "localhost:50051"},
		{Name: "content-type", Value: "application/grpc"},
	}
	if c.reqEncoding != "" {
		req = append(req, hpack.HeaderField{Name: "grpc-encoding", Value: c.reqEncoding})
	}
	require.NoError(t, sm.HandleFrame(headersFrame(t, 1, req, len(c.reqFrames) == 0), false, at))
	for i, f := range c.reqFrames {
		require.NoError(t, sm.HandleFrame(dataFrame(t, 1, i == len(c.reqFrames)-1, f), false, at))
	}
	resp := []hpack.HeaderField{{Name: ":status", Value: "200"}, {Name: "content-type", Value: "application/grpc"}}
	if c.respEncoding != "" {
		resp = append(resp, hpack.HeaderField{Name: "grpc-encoding", Value: c.respEncoding})
	}
	require.NoError(t, sm.HandleFrame(headersFrame(t, 1, resp, false), true, at.Add(time.Millisecond)))
	for _, f := range c.respFrames {
		require.NoError(t, sm.HandleFrame(dataFrame(t, 1, false, f), true, at.Add(time.Millisecond)))
	}
	require.NoError(t, sm.HandleFrame(headersFrame(t, 1, []hpack.HeaderField{
		{Name: "grpc-status", Value: "0"},
	}, true), true, at.Add(2*time.Millisecond)))
	streams := sm.GetCompleteStreams()
	require.Len(t, streams, 1)
	require.NotNil(t, streams[0].GRPCReq)
	require.NotNil(t, streams[0].GRPCResp)
	return streams[0]
}

func decoded(msgs []models.GrpcLengthPrefixedMessage) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.DecodedData)
	}
	return out
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// A streaming call is recorded with every message of each side, in wire
// order, whatever the DATA frames: server streaming, client streaming and
// bidi, with messages sharing a frame and a message split across two. Only
// the first was, so a recorded stream replayed against the app failed on
// the messages it never kept.
func TestIngressRecordsEveryMessageOfAStream(t *testing.T) {
	ann, bob, cy := grpcPayload(user(1, "Ann")), grpcPayload(user(2, "Bob")), grpcPayload(user(3, "Cy"))
	want := []string{
		CreateLengthPrefixedMessageFromPayload(ann).DecodedData,
		CreateLengthPrefixedMessageFromPayload(bob).DecodedData,
		CreateLengthPrefixedMessageFromPayload(cy).DecodedData,
	}
	all := join(ann, bob, cy)
	for name, c := range map[string]struct {
		call      ingressCall
		req, resp []string
	}{
		"server streaming, one frame": {ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respFrames: [][]byte{all}},
			[]string{""}, want},
		"server streaming, a message split across frames": {ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respFrames: [][]byte{all[:7], all[7:20], all[20:]}},
			[]string{""}, want},
		"client streaming": {ingressCall{reqFrames: [][]byte{join(ann, bob), cy}, respFrames: [][]byte{ann}},
			want, want[:1]},
		"bidi": {ingressCall{reqFrames: [][]byte{ann, bob}, respFrames: [][]byte{join(bob, cy)}},
			want[:2], want[1:]},
	} {
		t.Run(name, func(t *testing.T) {
			s := c.call.complete(t)
			require.NoError(t, s.MessageErr)
			assert.Equal(t, c.req, decoded(s.GRPCReq.AllMessages()), "request messages")
			assert.Equal(t, c.resp, decoded(s.GRPCResp.AllMessages()), "response messages")
			assert.False(t, s.GRPCReq.NoMessages)
			assert.False(t, s.GRPCResp.NoMessages)
		})
	}
}

// A compressed stream's messages are each inflated and kept uncompressed,
// as a compressed unary message is.
func TestIngressInflatesEveryCompressedMessageOfAStream(t *testing.T) {
	plain := [][]byte{user(1, "Ann"), user(2, "Bob")}
	var resp []byte
	var want []string
	for _, p := range plain {
		resp = append(resp, framedMsg(1, compressed(t, "gzip", p))...)
		want = append(want, CreateLengthPrefixedMessageFromPayload(grpcPayload(p)).DecodedData)
	}
	s := ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respEncoding: "gzip", respFrames: [][]byte{resp}}.complete(t)
	require.NoError(t, s.MessageErr)
	msgs := s.GRPCResp.AllMessages()
	assert.Equal(t, want, decoded(msgs))
	for i, m := range msgs {
		assert.Equal(t, uint(0), m.CompressionFlag, "message %d", i)
		assert.Equal(t, uint32(len(plain[i])), m.MessageLength, "message %d", i)
	}
}

// A unary call is recorded exactly as before: its one message in Body, no
// AdditionalMessages (kept off disk), so existing recordings do not churn. A
// side with no message (an answer of trailers only) keeps the shape it had:
// no body and NoMessages false, as the ingress simulate path reads it.
func TestIngressRecordsAUnaryCallAsBefore(t *testing.T) {
	ping := grpcPayload(user(7, "ping"))
	s := ingressCall{reqFrames: [][]byte{ping}, respFrames: [][]byte{ping}}.complete(t)
	require.NoError(t, s.MessageErr)
	assert.Equal(t, CreateLengthPrefixedMessageFromPayload(ping), s.GRPCReq.Body)
	assert.Nil(t, s.GRPCReq.AdditionalMessages)
	assert.Equal(t, CreateLengthPrefixedMessageFromPayload(ping), s.GRPCResp.Body)
	assert.Nil(t, s.GRPCResp.AdditionalMessages)

	empty := ingressCall{reqFrames: [][]byte{ping}}.complete(t)
	require.NoError(t, empty.MessageErr)
	assert.Equal(t, models.GrpcLengthPrefixedMessage{}, empty.GRPCResp.Body)
	assert.Nil(t, empty.GRPCResp.AdditionalMessages)
	assert.False(t, empty.GRPCResp.NoMessages)
}

// What a side's bytes cannot be read as keeps the contract it had. A
// compressed message cut short, after messages that were whole, is
// ErrUndecodableGrpcMessage (the call is not recorded); an uncompressed one
// cut short is kept as the bytes that came. A side's compressed messages
// together inflate to at most MaxGrpcInflateBytes: many small ones that add
// up past it are ErrDecompressedTooLarge.
func TestIngressKeepsWhatAStreamCannotBeReadAs(t *testing.T) {
	ann := grpcPayload(user(1, "Ann"))
	gz := framedMsg(1, compressed(t, "gzip", user(2, "Bob")))
	s := ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respEncoding: "gzip", respFrames: [][]byte{join(ann, gz[:len(gz)-3])}}.complete(t)
	assert.True(t, errors.Is(s.MessageErr, ErrUndecodableGrpcMessage), "a compressed message cut short: %v", s.MessageErr)

	cut := grpcPayload(user(3, "Cy"))
	s = ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respFrames: [][]byte{join(ann, cut[:len(cut)-2])}}.complete(t)
	require.NoError(t, s.MessageErr)
	assert.Equal(t, []string{
		CreateLengthPrefixedMessageFromPayload(ann).DecodedData,
		CreateLengthPrefixedMessageFromPayload(cut[:len(cut)-2]).DecodedData,
	}, decoded(s.GRPCResp.AllMessages()), "an uncompressed message cut short, after a whole one")

	part := framedMsg(1, compressed(t, "gzip", bytes.Repeat([]byte{0}, MaxGrpcInflateBytes/2+1)))
	s = ingressCall{reqFrames: [][]byte{grpcPayload(nil)}, respEncoding: "gzip", respFrames: [][]byte{join(part, part)}}.complete(t)
	assert.True(t, errors.Is(s.MessageErr, ErrDecompressedTooLarge), "two that add up past the limit: %v", s.MessageErr)
}

// plainMessage is payload as one uncompressed gRPC message on the wire.
func plainMessage(payload []byte) []byte {
	b := []byte{0, 0, 0, 0, 0}
	b[1], b[2], b[3], b[4] = byte(len(payload)>>24), byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	return append(b, payload...)
}

// A side's uncompressed messages are bounded together as compressed ones
// are (MaxGrpcInflateBytes): a stream of many messages, each small, is no
// test case past it, as one large message is not. The messages before the
// one that crosses it come back with the error. Mutation: drop the bound on
// uncompressed messages.
func TestIngressMessagesBoundsAStreamsUncompressedMessagesTogether(t *testing.T) {
	half := bytes.Repeat([]byte{'a'}, MaxGrpcInflateBytes/2)
	raw := append(append(plainMessage(half), plainMessage(half)...), plainMessage([]byte("x"))...)
	msgs, err := ingressMessages(raw, "")
	require.ErrorIs(t, err, ErrDecompressedTooLarge)
	assert.Len(t, msgs, 2)

	msgs, err = ingressMessages(append(plainMessage(half), plainMessage(half)...), "")
	require.NoError(t, err, "messages that come to the bound are within it")
	assert.Len(t, msgs, 2)
}

// Bytes too few for a prefix after a message are no message: dropped, not
// recorded as an extra empty one. Alone, they are the side's one message, as
// they always were. Mutation: drop the off > 0 break.
func TestIngressMessagesDropsAFragmentAfterAMessage(t *testing.T) {
	msgs, err := ingressMessages(append(plainMessage(user(1, "a")), 0, 0, 0), "")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, uint32(len(user(1, "a"))), msgs[0].MessageLength)

	msgs, err = ingressMessages([]byte{0, 0, 0}, "")
	require.NoError(t, err)
	assert.Len(t, msgs, 1, "a side of fewer bytes than a prefix keeps them, as it always did")
}
