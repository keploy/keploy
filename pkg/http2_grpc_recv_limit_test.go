package pkg

import (
	"context"
	"encoding/binary"
	"strconv"
	"testing"
	"time"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
)

// bytesMsg is a message of field 1 (bytes) holding n deterministic bytes.
func bytesMsg(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	out := append([]byte{0x0a}, binary.AppendUvarint(nil, uint64(n))...)
	return append(out, b...)
}

func recordedAnswer(tc *models.TestCase, msgs ...[]byte) {
	rec := make([]models.GrpcLengthPrefixedMessage, len(msgs))
	for i, m := range msgs {
		rec[i] = models.GrpcLengthPrefixedMessage{MessageLength: uint32(len(m)), DecodedData: protoscope.Write(m, protoscope.WriterOptions{})}
	}
	tc.GrpcResp.SetMessages(rec)
}

// TestSimulateGRPC_AnswerOverFourMiBReplays: an answer message over grpc-go's
// 4 MiB client default was refused with RESOURCE_EXHAUSTED ("received
// message larger than max"), so a test case recorded with one (the recorders
// keep up to 5 MiB a side) failed on every replay. The limit follows the
// recording now.
func TestSimulateGRPC_AnswerOverFourMiBReplays(t *testing.T) {
	msg := bytesMsg(4<<20 + 512<<10) // 4.5 MiB
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{msg}})
	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	recordedAnswer(tc, msg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := SimulateGRPC(ctx, tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 30})
	if err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	if got := resp.Trailers.OrdinaryHeaders["grpc-status"]; got != "0" {
		t.Fatalf("grpc-status = %q (%s), want 0: the 4.5 MiB answer the recording holds was refused", got, resp.Trailers.OrdinaryHeaders["grpc-message"])
	}
	got := resp.AllMessages()
	if len(got) != 1 {
		t.Fatalf("got %d messages, want 1 of %d bytes", len(got), len(msg))
	}
	if int(got[0].MessageLength) != len(msg) {
		t.Fatalf("got message of %d bytes, want %d bytes", got[0].MessageLength, len(msg))
	}
}

// TestSimulateGRPC_AnswerFarPastItsRecordingIsRefused pins the bound: an
// answer message more than twice its recording (and over 4 MiB) is refused by
// gRPC's own max receive size, not read whole: the test fails on its status.
func TestSimulateGRPC_AnswerFarPastItsRecordingIsRefused(t *testing.T) {
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{bytesMsg(4<<20 + 512<<10)}})
	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	recordedAnswer(tc, bytesMsg(1<<20))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := SimulateGRPC(ctx, tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 30})
	if err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	if got, want := resp.Trailers.OrdinaryHeaders["grpc-status"], strconv.Itoa(int(codes.ResourceExhausted)); got != want {
		t.Fatalf("grpc-status = %q, want %s (RESOURCE_EXHAUSTED): a 4.5 MiB answer to a 1 MiB recording must hit the limit", got, want)
	}
}

func TestGrpcRecvLimit(t *testing.T) {
	msg := func(length uint32, text string) models.GrpcLengthPrefixedMessage {
		return models.GrpcLengthPrefixedMessage{MessageLength: length, DecodedData: text}
	}
	resp := func(msgs ...models.GrpcLengthPrefixedMessage) models.GrpcResp {
		var r models.GrpcResp
		r.SetMessages(msgs)
		return r
	}
	for _, c := range []struct {
		name string
		resp models.GrpcResp
		want int
	}{
		{"no message: grpc-go's default", resp(), 4 << 20},
		{"small: the default", resp(msg(1024, "1: {}")), 4 << 20},
		{"3 MiB: twice it plus 64 KiB", resp(msg(3<<20, "")), 6<<20 + 64<<10},
		{"the largest of a stream", resp(msg(10, ""), msg(5<<20, ""), msg(20, "")), 10<<20 + 64<<10},
		{"a text longer than its length", resp(msg(1, string(make([]byte, 3<<20)))), 6<<20 + 64<<10},
		{"large recording capped at single 64 MiB limit", resp(msg(40<<20, "")), grpcMaxRecvMsgSize},
		{"past int32: capped at single 64 MiB limit", resp(msg(1<<31-1, "")), grpcMaxRecvMsgSize},
	} {
		if got := grpcRecvLimit(c.resp); got != c.want {
			t.Errorf("%s: grpcRecvLimit = %d, want %d", c.name, got, c.want)
		}
	}
}
