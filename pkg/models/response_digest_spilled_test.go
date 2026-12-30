package models

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestResponsePayloadDigest_StreamingMatchesJSONMarshal(t *testing.T) {
	rs := &mysql.TextResultSet{
		Columns: []*mysql.ColumnDefinition41{{Name: "val", Type: byte(mysql.FieldTypeString)}},
		Rows: []*mysql.TextRow{
			{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "val", Value: "alpha\nbeta"}}},
			{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "val", Value: strings.Repeat("z", 16*1024)}}},
		},
	}
	m := &Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: rs}}},
		},
	}
	gotBytes, gotDigest := ResponsePayloadDigest(m)

	raw, err := json.Marshal(rs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	wantDigest := sha256.Sum256(raw)
	if gotBytes != int64(len(raw)) || gotDigest != wantDigest {
		t.Fatalf("ResponsePayloadDigest = (%d, %x), want (%d, %x)", gotBytes, gotDigest, len(raw), wantDigest)
	}

	// nil Mongo message must match json.Marshal(nil) ("null") byte-for-byte.
	mNil := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoResponses: []MongoResponse{{Message: nil}},
		},
	}
	nilBytes, nilDigest := ResponsePayloadDigest(mNil)
	wantNilRaw, _ := json.Marshal(nil)
	wantNilDigest := sha256.Sum256(wantNilRaw)
	if nilBytes != int64(len(wantNilRaw)) || nilDigest != wantNilDigest {
		t.Fatalf("nil Mongo ResponsePayloadDigest = (%d, %x), want (%d, %x)", nilBytes, nilDigest, len(wantNilRaw), wantNilDigest)
	}
}

func TestDBUserViewProof_AddMySQLSpilledSelect(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	hs := func(connID, user, db string, ts time.Time) *Mock {
		return &Mock{
			Name: "hs-" + user,
			Kind: MySQL,
			Spec: MockSpec{
				Metadata:         map[string]string{"connID": connID},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.HandshakeResponse41Packet{Username: user, Database: db}}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{}}}},
			},
		}
	}
	makeSelect := func(name, connID, val string, ts time.Time, spilled bool) *Mock {
		m := &Mock{
			Name: name,
			Kind: MySQL,
			Spec: MockSpec{
				Metadata: map[string]string{"connID": connID},
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: "SELECT v FROM items WHERE id = 1"},
						},
					},
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		rowRS := &mysql.TextResultSet{
			Columns: []*mysql.ColumnDefinition41{{Name: "v", Type: byte(mysql.FieldTypeString)}},
			Rows: []*mysql.TextRow{
				{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "v", Value: val}}},
			},
		}
		resps := []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: rowRS}}}
		if spilled {
			m.SetResponsePayloadHydrator(func() (SpilledResponse, error) {
				return SpilledResponse{MySQL: resps}, nil
			})
		} else {
			m.Spec.MySQLResponses = resps
		}
		return m
	}

	// Build two proofs with alternating A, B, A, B reads (required by
	// DBUserViewProof): inline vs spilled. A spilled SELECT must NEVER be
	// misclassified as a write (op=2), must prove UsersSeeDifferentDataOn
	// identically to inline, and must not mutate the spilled mock in place.
	bInline := NewDBUserViewProofBuilder(MySQL)
	bInline.Add(hs("c-alice", "alice", "appdb", base))
	bInline.Add(hs("c-bob", "bob", "appdb", base.Add(2*time.Millisecond)))
	bInline.Add(makeSelect("m-u1-a", "c-alice", "row-alice", base.Add(1*time.Second), false))
	bInline.Add(makeSelect("m-u2-a", "c-bob", "row-bob", base.Add(2*time.Second), false))
	bInline.Add(makeSelect("m-u1-b", "c-alice", "row-alice", base.Add(3*time.Second), false))
	bInline.Add(makeSelect("m-u2-b", "c-bob", "row-bob", base.Add(4*time.Second), false))
	pInline := bInline.Finalize()

	spilled1 := makeSelect("m-u1-a", "c-alice", "row-alice", base.Add(1*time.Second), true)
	spilled2 := makeSelect("m-u2-a", "c-bob", "row-bob", base.Add(2*time.Second), true)
	spilled3 := makeSelect("m-u1-b", "c-alice", "row-alice", base.Add(3*time.Second), true)
	spilled4 := makeSelect("m-u2-b", "c-bob", "row-bob", base.Add(4*time.Second), true)
	bSpilled := NewDBUserViewProofBuilder(MySQL)
	bSpilled.Add(hs("c-alice", "alice", "appdb", base))
	bSpilled.Add(hs("c-bob", "bob", "appdb", base.Add(2*time.Millisecond)))
	bSpilled.Add(spilled1)
	bSpilled.Add(spilled2)
	bSpilled.Add(spilled3)
	bSpilled.Add(spilled4)
	pSpilled := bSpilled.Finalize()

	q := DBUserProofQuestion{Kind: MySQL, Database: "appdb", Statement: "SELECT v FROM items WHERE id = 1"}
	vInline := pInline.UsersSeeDifferentDataOn(q, "alice", "bob")
	vSpilled := pSpilled.UsersSeeDifferentDataOn(q, "alice", "bob")
	if !vInline || !vSpilled {
		t.Fatalf("UsersSeeDifferentDataOn inline=%v spilled=%v, want both true", vInline, vSpilled)
	}
	if len(spilled1.Spec.MySQLResponses) != 0 || !spilled1.HasSpilledResponse() {
		t.Fatalf("addMySQL mutated spilled mock in place")
	}
}
