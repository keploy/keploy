// A gRPC server with no .proto anywhere: it writes its answer as raw
// protobuf bytes, so keploy records and compares it by field number alone.
//
// Its answer to every call:
//
//	1: "Appointment created successfully"   (string)
//	2: 1                                    (varint)
//	5: {9: "<a new UUID>", 10: "2026-12-14T10:00:00Z"}
//
// Field 5.9, nested, changes every call. SHAPE changes the answer's shape:
// "added" adds field 6, "removed" drops field 1 and "wire" writes field 2 as
// a string. "app call" makes one call to a running server.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	addr   = "127.0.0.1:50072"
	method = "/appointments.v1.AppointmentService/CreateAppointment"
)

// rawCodec sends and receives the message bytes as they are.
type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) { return *(v.(*[]byte)), nil }
func (rawCodec) Unmarshal(b []byte, v any) error {
	*(v.(*[]byte)) = append([]byte(nil), b...)
	return nil
}
func (rawCodec) Name() string { return "proto" }

func answer(shape string) []byte {
	var inner []byte
	inner = protowire.AppendTag(inner, 9, protowire.BytesType)
	inner = protowire.AppendString(inner, uuid.NewString())
	inner = protowire.AppendTag(inner, 10, protowire.BytesType)
	inner = protowire.AppendString(inner, "2026-12-14T10:00:00Z")

	var b []byte
	if shape != "removed" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, "Appointment created successfully")
	}
	if shape == "wire" {
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendString(b, "confirmed")
	} else {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
	}
	b = protowire.AppendTag(b, 5, protowire.BytesType)
	b = protowire.AppendBytes(b, inner)
	if shape == "added" {
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendString(b, "room 4")
	}
	return b
}

func serve() {
	shape := os.Getenv("SHAPE")
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	s := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, st grpc.ServerStream) error {
		var req []byte
		if err := st.RecvMsg(&req); err != nil {
			return err
		}
		resp := answer(shape)
		return st.SendMsg(&resp)
	}))
	log.Printf("listening on %s (shape %q)", addr, shape)
	log.Fatal(s.Serve(lis))
}

func call() {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(rawCodec{})))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	var req []byte
	req = protowire.AppendTag(req, 1, protowire.BytesType)
	req = protowire.AppendString(req, "patient-42")
	var resp []byte
	// A stalled call fails the lane now, not at the job's timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := conn.Invoke(ctx, method, &req, &resp); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("answered %d bytes\n", len(resp))
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "call" {
		call()
		return
	}
	serve()
}
