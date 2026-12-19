package pkg

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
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
// gRPC's own max receive size, not read whole: the test fails on its status
// and logs the CLI's recording-derived receive limit so it is not confused with
// an application-returned RESOURCE_EXHAUSTED.
func TestSimulateGRPC_AnswerFarPastItsRecordingIsRefused(t *testing.T) {
	oversized := bytesMsg(4<<20 + 512<<10)
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{oversized}})
	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	recordedAnswer(tc, bytesMsg(1<<20))

	core, logs := observer.New(zapcore.WarnLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := SimulateGRPC(ctx, tc, "set", zap.New(core), SimulationConfig{APITimeout: 30})
	if err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	if got, want := resp.Trailers.OrdinaryHeaders["grpc-status"], strconv.Itoa(int(codes.ResourceExhausted)); got != want {
		t.Fatalf("grpc-status = %q, want %s (RESOURCE_EXHAUSTED): a 4.5 MiB answer to a 1 MiB recording must hit the limit", got, want)
	}
	entries := logs.FilterMessage("gRPC response exceeded CLI recording-derived receive limit").All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 CLI receive-limit warning log, got %d (%v)", len(entries), logs.All())
	}
	ctxMap := entries[0].ContextMap()
	wantLimit := int64(grpcRecvLimit(tc.GrpcResp))
	if got := ctxMap["recv_limit_bytes"]; got != wantLimit {
		t.Fatalf("logged recv_limit_bytes = %v, want %d", got, wantLimit)
	}
	if got := ctxMap["received_bytes"]; got != int64(len(oversized)) {
		t.Fatalf("logged received_bytes = %v, want %d", got, len(oversized))
	}
	if _, present := ctxMap["grpc_message"]; present {
		t.Fatalf("CLI receive-limit warning must not log raw grpc_message: %v", ctxMap)
	}
}

// TestSimulateGRPC_SecondStreamingMessageOverLimitLogsCLIRecvLimit verifies
// that when the server sends a normal first message followed by an oversized
// second message, the CLI's receive cap still fires with sawHeader=true and
// sawTrailer=false and emits exactly one receive-limit warning.
func TestSimulateGRPC_SecondStreamingMessageOverLimitLogsCLIRecvLimit(t *testing.T) {
	oversized := bytesMsg(4<<20 + 512<<10)
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("ok"), oversized}})
	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	recordedAnswer(tc, bytesMsg(1<<20))

	core, logs := observer.New(zapcore.WarnLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := SimulateGRPC(ctx, tc, "set", zap.New(core), SimulationConfig{APITimeout: 30})
	if err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	if got, want := resp.Trailers.OrdinaryHeaders["grpc-status"], strconv.Itoa(int(codes.ResourceExhausted)); got != want {
		t.Fatalf("grpc-status = %q, want %s (RESOURCE_EXHAUSTED)", got, want)
	}
	entries := logs.FilterMessage("gRPC response exceeded CLI recording-derived receive limit").All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 CLI receive-limit warning log, got %d (%v)", len(entries), logs.All())
	}
	ctxMap := entries[0].ContextMap()
	wantLimit := int64(grpcRecvLimit(tc.GrpcResp))
	if got := ctxMap["recv_limit_bytes"]; got != wantLimit {
		t.Fatalf("logged recv_limit_bytes = %v, want %d", got, wantLimit)
	}
	if got := ctxMap["received_bytes"]; got != int64(len(oversized)) {
		t.Fatalf("logged received_bytes = %v, want %d", got, len(oversized))
	}
	if _, present := ctxMap["grpc_message"]; present {
		t.Fatalf("CLI receive-limit warning must not log raw grpc_message: %v", ctxMap)
	}
}

// TestSimulateGRPC_AppResourceExhaustedDoesNotLogCLIRecvLimit verifies that
// application-returned errors (plain RESOURCE_EXHAUSTED, wrapped upstream
// limit text, trailing-suffix limit text, a server's own different-limit
// error, or non-RESOURCE_EXHAUSTED carrying the same text) do not emit the
// CLI receive-limit warning and never write raw server status text into logs.
func TestSimulateGRPC_AppResourceExhaustedDoesNotLogCLIRecvLimit(t *testing.T) {
	for _, tcCase := range []struct {
		name     string
		rawMsg   string
		wantCode codes.Code
		respond  [][]byte
	}{
		{"plain_quota_exhausted", "quota exceeded for tenant-alpha", codes.ResourceExhausted, nil},
		{"wrapped_upstream_limit", "upstream internal-host: grpc: received message larger than max (5000000 vs. 4194304)", codes.ResourceExhausted, nil},
		{"trailing_suffix_limit", "grpc: received message larger than max (5000000 vs. 4194304) extra-detail", codes.ResourceExhausted, nil},
		{"server_different_limit", "grpc: received message larger than max (5242880 vs. 1048576)", codes.ResourceExhausted, nil},
		{"exact_4mib_limit_trailers_only", "grpc: received message larger than max (5000000 vs. 4194304)", codes.ResourceExhausted, nil},
		{"exact_4mib_limit_after_headers_and_msg", "grpc: received message larger than max (5000000 vs. 4194304)", codes.ResourceExhausted, [][]byte{pbMsg("partial")}},
		{"exact_4mib_decompressed_max_only", "grpc: received message after decompression larger than max 4194304", codes.ResourceExhausted, nil},
		{"wrong_code_with_limit_text", "grpc: received message larger than max (5000000 vs. 4194304)", codes.Internal, nil},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			addr := startStreamingServer(t, &streamingServer{respond: tcCase.respond, st: status.Error(tcCase.wantCode, tcCase.rawMsg)})
			tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
			recordedAnswer(tc, bytesMsg(1<<10))

			core, logs := observer.New(zapcore.DebugLevel)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			resp, err := SimulateGRPC(ctx, tc, "set", zap.New(core), SimulationConfig{APITimeout: 30})
			if err != nil {
				t.Fatalf("SimulateGRPC: %v", err)
			}
			if got, want := resp.Trailers.OrdinaryHeaders["grpc-status"], strconv.Itoa(int(tcCase.wantCode)); got != want {
				t.Fatalf("grpc-status = %q, want %s", got, want)
			}
			if entries := logs.FilterMessage("gRPC response exceeded CLI recording-derived receive limit").All(); len(entries) != 0 {
				t.Fatalf("unexpected CLI receive-limit warning for %s: %v", tcCase.name, entries)
			}
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, tcCase.rawMsg) {
					t.Fatalf("log message unexpectedly contained raw server status text %q: %q", tcCase.rawMsg, entry.Message)
				}
				for _, field := range entry.Context {
					val := field.String
					if field.Interface != nil {
						val = fmt.Sprint(field.Interface)
					}
					if strings.Contains(val, tcCase.rawMsg) {
						t.Fatalf("log field %q unexpectedly contained raw server status text %q: %q", field.Key, tcCase.rawMsg, val)
					}
				}
			}
		})
	}
}

// TestSimulateGRPC_ServerDefaultRequestLimitDoesNotLogCLIRecvLimit exercises a
// real grpc-go server at its default 4 MiB max receive size refusing a >4 MiB
// unary request (processUnaryRPC returns "grpc: received message larger than
// max (X vs. 4194304)" verbatim) while SimulateGRPC's recording-derived client
// limit is also at its 4 MiB floor. The refusal came from the server, so
// SimulateGRPC must record RESOURCE_EXHAUSTED with zero CLI receive-limit
// warnings.
func TestSimulateGRPC_ServerDefaultRequestLimitDoesNotLogCLIRecvLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	type dummySvc interface{}
	var svc dummySvc = struct{}{}
	g := grpc.NewServer(grpc.ForceServerCodec(rawSrvCodec{}))
	g.RegisterService(&grpc.ServiceDesc{
		ServiceName: "pkg.Svc",
		HandlerType: (*dummySvc)(nil),
		Methods: []grpc.MethodDesc{
			{
				MethodName: "Method",
				Handler: func(_ any, _ context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
					var req rawMessage
					if err := dec(&req); err != nil {
						return nil, err
					}
					return &rawMessage{data: pbMsg("unexpected-ok")}, nil
				},
			},
		},
	}, svc)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = g.Serve(ln)
	}()
	t.Cleanup(func() {
		g.Stop()
		_ = ln.Close()
		<-serveDone
	})

	oversizedReq := bytesMsg(4<<20 + 512<<10) // 4.5 MiB > grpc-go default 4 MiB server limit
	reqMsg := models.GrpcLengthPrefixedMessage{
		MessageLength: uint32(len(oversizedReq)),
		DecodedData:   protoscope.Write(oversizedReq, protoscope.WriterOptions{}),
	}
	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{reqMsg})
	recordedAnswer(tc, bytesMsg(1<<10)) // keeps client grpcRecvLimit at 4 MiB floor

	core, logs := observer.New(zapcore.WarnLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := SimulateGRPC(ctx, tc, "set", zap.New(core), SimulationConfig{APITimeout: 30})
	if err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	if got, want := resp.Trailers.OrdinaryHeaders["grpc-status"], strconv.Itoa(int(codes.ResourceExhausted)); got != want {
		t.Fatalf("grpc-status = %q, want %s (RESOURCE_EXHAUSTED)", got, want)
	}
	if gotMsg := resp.Trailers.OrdinaryHeaders["grpc-message"]; !strings.Contains(gotMsg, "grpc: received message larger than max (") || !strings.Contains(gotMsg, " vs. 4194304)") {
		t.Fatalf("grpc-message = %q, expected grpc-go default 4 MiB server refusal text", gotMsg)
	}
	if entries := logs.FilterMessage("gRPC response exceeded CLI recording-derived receive limit").All(); len(entries) != 0 {
		t.Fatalf("server request-size refusal must not log CLI receive-limit warning, got %v", entries)
	}
}

func TestParseCLIGRPCRecvLimitRefusal(t *testing.T) {
	const lim = 4 << 20
	for _, c := range []struct {
		name      string
		st        *status.Status
		limit     int
		wantBytes int
		wantMatch bool
	}{
		{"uncompressed_exact", status.New(codes.ResourceExhausted, "grpc: received message larger than max (4718597 vs. 4194304)"), lim, 4718597, true},
		{"decompressed_pair_exact", status.New(codes.ResourceExhausted, "grpc: message after decompression larger than max (5242880 vs. 4194304)"), lim, 5242880, true},
		{"decompressed_max_only", status.New(codes.ResourceExhausted, "grpc: received message after decompression larger than max 4194304"), lim, 0, true},
		{"mismatched_limit", status.New(codes.ResourceExhausted, "grpc: received message larger than max (4718597 vs. 1048576)"), lim, 0, false},
		{"wrapped_prefix", status.New(codes.ResourceExhausted, "upstream: grpc: received message larger than max (4718597 vs. 4194304)"), lim, 0, false},
		{"trailing_suffix_pair", status.New(codes.ResourceExhausted, "grpc: received message larger than max (4718597 vs. 4194304) trailing"), lim, 0, false},
		{"trailing_suffix_decomp", status.New(codes.ResourceExhausted, "grpc: received message after decompression larger than max 4194304 trailing"), lim, 0, false},
		{"received_equal_limit", status.New(codes.ResourceExhausted, "grpc: received message larger than max (4194304 vs. 4194304)"), lim, 0, false},
		{"received_less_than_limit", status.New(codes.ResourceExhausted, "grpc: received message larger than max (1024 vs. 4194304)"), lim, 0, false},
		{"signed_number_rejected", status.New(codes.ResourceExhausted, "grpc: received message larger than max (+4718597 vs. 4194304)"), lim, 0, false},
		{"wrong_code", status.New(codes.Internal, "grpc: received message larger than max (4718597 vs. 4194304)"), lim, 0, false},
		{"nil_status", nil, lim, 0, false},
		{"non_positive_limit", status.New(codes.ResourceExhausted, "grpc: received message larger than max (4718597 vs. 4194304)"), 0, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			gotBytes, gotMatch := parseCLIGRPCRecvLimitRefusal(c.st, c.limit)
			if gotMatch != c.wantMatch || gotBytes != c.wantBytes {
				t.Fatalf("parseCLIGRPCRecvLimitRefusal = (%d, %v), want (%d, %v)", gotBytes, gotMatch, c.wantBytes, c.wantMatch)
			}
		})
	}
}

func TestGrpcRecvOriginTracker(t *testing.T) {
	var nilTracker *grpcRecvOriginTracker
	if nilTracker.isClientRecvOrigin() {
		t.Fatalf("nil tracker must report false")
	}

	for _, c := range []struct {
		name   string
		events []stats.RPCStats
		want   bool
	}{
		{"no_header_no_trailer_preheader_error", nil, false},
		{"header_only_client_recv_refusal", []stats.RPCStats{&stats.InHeader{}}, true},
		{"trailer_only_server_status", []stats.RPCStats{&stats.InTrailer{}}, false},
		{"header_then_trailer_server_status", []stats.RPCStats{&stats.InHeader{}, &stats.InTrailer{}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := &grpcRecvOriginTracker{}
			for _, ev := range c.events {
				tr.HandleRPC(context.Background(), ev)
			}
			if got := tr.isClientRecvOrigin(); got != c.want {
				t.Fatalf("isClientRecvOrigin() = %v, want %v", got, c.want)
			}
		})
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
