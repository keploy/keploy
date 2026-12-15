// A gRPC server with no .proto anywhere: it writes its answer as raw
// protobuf bytes, so keploy records and compares it by field number alone.
//
// Its answer to every call:
//
//	1: "Appointment created successfully"  (string)
//	2: 1                                   (varint)
//	5: {9: "<a new UUID>", 10: "2026-12-14T10:00:00Z"}
//	7: {8: "<SLOT, default 09:00>"}        (a string alone in a message alone in field 7)
//	12: 7.5                                (a double)
//	11: {1: "room 1", 2: 1}                (a repeated message: two rooms, in order)
//	11: {1: "room 2", 2: 2}
//	13: [4, 5, 6]                          (a packed repeated int32: one field, three elements)
//
// Field 5.9, nested, changes every call. Field 7.8 is SLOT, a time slot the
// lane sets per run: "54:55" reads, by chance, as a message holding a
// fixed32, which protoscope writes on field 7's line with the fixed32's bits
// as a remark after the last closing brace, and field 12's remark (a double's
// bits) padded to line up with it. SHAPE changes the answer's shape:
// "added" adds field 6, "removed" drops field 1, "wire" writes field 2 as
// a string and "reordered" answers room 3, then room 1 (field 11): room 1
// moved to the second place, room 2 drifted to room 3, a reorder with a
// drift, no room at its recorded position. "permuted" answers field 13's
// elements in another order (6, 4, 5), nothing else changed.
// "app call" makes one call to a running server.
package main

import (
	"context"
	"fmt"
	"log"
	"math"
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

func answer(shape, slot string) []byte {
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
	var slotMsg []byte
	slotMsg = protowire.AppendTag(slotMsg, 8, protowire.BytesType)
	slotMsg = protowire.AppendString(slotMsg, slot)
	b = protowire.AppendTag(b, 7, protowire.BytesType)
	b = protowire.AppendBytes(b, slotMsg)
	b = protowire.AppendTag(b, 12, protowire.Fixed64Type)
	b = protowire.AppendFixed64(b, math.Float64bits(7.5))
	rooms := []uint64{1, 2}
	if shape == "reordered" {
		rooms[0], rooms[1] = 3, rooms[0]
	}
	for _, room := range rooms {
		var msg []byte
		msg = protowire.AppendTag(msg, 1, protowire.BytesType)
		msg = protowire.AppendString(msg, fmt.Sprintf("room %d", room))
		msg = protowire.AppendTag(msg, 2, protowire.VarintType)
		msg = protowire.AppendVarint(msg, room)
		b = protowire.AppendTag(b, 11, protowire.BytesType)
		b = protowire.AppendBytes(b, msg)
	}
	codes := []uint64{4, 5, 6}
	if shape == "permuted" {
		codes = []uint64{6, 4, 5}
	}
	var packed []byte
	for _, c := range codes {
		packed = protowire.AppendVarint(packed, c)
	}
	b = protowire.AppendTag(b, 13, protowire.BytesType)
	b = protowire.AppendBytes(b, packed)
	if shape == "added" {
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendString(b, "room 4")
	}
	return b
}

func serve() {
	shape := os.Getenv("SHAPE")
	slot := os.Getenv("SLOT")
	if slot == "" {
		slot = "09:00"
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	s := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, st grpc.ServerStream) error {
		var req []byte
		if err := st.RecvMsg(&req); err != nil {
			return err
		}
		resp := answer(shape, slot)
		return st.SendMsg(&resp)
	}))
	log.Printf("listening on %s (shape %q, slot %q)", addr, shape, slot)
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
