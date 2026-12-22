package learn

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestR25_BinaryRequestObjectID verifies [plg-87] Q3:
// When a test case sends a binary request body (e.g. application/octet-stream
// file upload to Parse Server), an ObjectID counts as given by the client ONLY
// if the decoded request body (after decoding any declared Content-Encoding)
// holds it as 24-hex ASCII, 12 raw bytes, or base64 of those 12 bytes (or if
// readable non-body request parts hold it). A minted ObjectID absent from the
// binary body is allowed; a missing, truncated, corrupt, or unknown-encoding
// body fails closed; and any non-ObjectID change still fails closed.
func TestR25_BinaryRequestObjectID(t *testing.T) {
	const (
		recOID  = "6730a1c2e4b0d1f2a3c4d5e7"
		liveOID = "6730a2f0b7c8e9d0f1a2b3c5"
		oidPath = "body.cmd.documents.0._id.$oid"
	)
	recRaw, err := hex.DecodeString(recOID)
	if err != nil {
		t.Fatal(err)
	}
	liveRaw, err := hex.DecodeString(liveOID)
	if err != nil {
		t.Fatal(err)
	}
	gzipBytes := func(b []byte) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	zlibBytes := func(b []byte) []byte {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	makeReq := func(bodyRec, bodyLive []byte, extra ...models.TestRequestPart) *models.TestRequest {
		parts := []models.TestRequestPart{
			{Name: "url", Recorded: "http://app/parse/files/avatar.bin", Sent: "http://app/parse/files/avatar.bin"},
			{Name: "header.Content-Type", Recorded: "application/octet-stream", Sent: "application/octet-stream"},
			{Name: "body", Recorded: string(bodyRec), Sent: string(bodyLive)},
		}
		parts = append(parts, extra...)
		return &models.TestRequest{Test: "post-files-1", Parts: parts}
	}

	decideOID := func(req *models.TestRequest, rec, live string) []Decision {
		in := oInput(oidPath, rec, live, []Earlier{GivenRequest(req)}, nil)
		return Decide(in)
	}

	classifyOID := func(req *models.TestRequest, rec, live string) Learned {
		base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		got := ClassifyFollowing(
			clockedDrifts(),
			[]string{oidPath},
			Shape{Leaves: map[string]Leaf{oidPath: {Path: oidPath, Noise: oidPath, Type: String, Value: live}}},
			Shape{Leaves: map[string]Leaf{oidPath: {Path: oidPath, Noise: oidPath, Type: String, Value: rec}}},
			base.Add(20*time.Millisecond),
			[]Earlier{GivenRequest(req)},
			nil,
			nil,
			nil,
			nil,
		)
		if len(got) != 1 {
			t.Fatalf("ClassifyFollowing returned %d items, want 1", len(got))
		}
		return got[0]
	}

	plainBin := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03, 0xde, 0xad, 0xbe, 0xef}

	t.Run("(a) minted ObjectID absent from binary octet-stream body is allowed", func(t *testing.T) {
		req := makeReq(plainBin, plainBin)
		ds := decideOID(req, recOID, liveOID)
		if len(ds) != 1 || ds[0].Outcome != OutcomeFresh {
			t.Fatalf("Decide on minted ObjectID with binary body: got %s, want OutcomeFresh", oDescribe(ds))
		}
		cl := classifyOID(req, recOID, liveOID)
		if cl.Kind != KindNoise {
			t.Fatalf("ClassifyFollowing on minted ObjectID with binary body: got %s (%q), want KindNoise", cl.Kind, cl.Why)
		}
	})

	t.Run("(b) client-sent ObjectID present as 24-hex ASCII in binary body is refused", func(t *testing.T) {
		withHex := append(append([]byte{0x00, 0x01}, []byte(recOID)...), 0x02, 0x03)
		req := makeReq(withHex, withHex)
		ds := decideOID(req, recOID, liveOID)
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("Decide with 24-hex ObjectID in binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		cl := classifyOID(req, recOID, liveOID)
		if cl.Kind != KindUnaccounted {
			t.Fatalf("ClassifyFollowing with 24-hex ObjectID in binary body: got %s (%q), want KindUnaccounted", cl.Kind, cl.Why)
		}
	})

	t.Run("(c) client-sent ObjectID present as 12 raw bytes in binary body is refused", func(t *testing.T) {
		withRawRec := append(append([]byte{0x00, 0xff}, recRaw...), 0xee)
		withRawLive := append(append([]byte{0x00, 0xff}, liveRaw...), 0xee)
		req := makeReq(withRawRec, withRawLive)
		ds := decideOID(req, recOID, liveOID)
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("Decide with 12-byte raw ObjectID in binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		cl := classifyOID(req, recOID, liveOID)
		if cl.Kind != KindUnaccounted {
			t.Fatalf("ClassifyFollowing with 12-byte raw ObjectID in binary body: got %s (%q), want KindUnaccounted", cl.Kind, cl.Why)
		}
	})

	t.Run("(d) client-sent ObjectID present as base64 of 12 bytes in binary body is refused", func(t *testing.T) {
		b64Std := base64.StdEncoding.EncodeToString(recRaw)
		withB64 := append(append([]byte{0x00, 0x01}, []byte(b64Std)...), 0x02)
		req := makeReq(withB64, withB64)
		ds := decideOID(req, recOID, liveOID)
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("Decide with base64 ObjectID in binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		cl := classifyOID(req, recOID, liveOID)
		if cl.Kind != KindUnaccounted {
			t.Fatalf("ClassifyFollowing with base64 ObjectID in binary body: got %s (%q), want KindUnaccounted", cl.Kind, cl.Why)
		}
	})

	t.Run("(e) gzip and deflate encoded binary bodies decode before checking", func(t *testing.T) {
		// Gzip containing client-sent ObjectID -> REFUSED.
		gzHeld := gzipBytes(append([]byte{0x00, 0x01}, recRaw...))
		reqHeld := makeReq(gzHeld, gzHeld, models.TestRequestPart{Name: "header.Content-Encoding", Recorded: "gzip", Sent: "gzip"})
		if ds := decideOID(reqHeld, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("Decide on gzip body holding ObjectID: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Gzip NOT containing ObjectID -> ALLOWED.
		gzClean := gzipBytes(plainBin)
		reqClean := makeReq(gzClean, gzClean, models.TestRequestPart{Name: "header.Content-Encoding", Recorded: "gzip", Sent: "gzip"})
		if ds := decideOID(reqClean, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeFresh {
			t.Fatalf("Decide on clean gzip body: got %s, want OutcomeFresh", oDescribe(ds))
		}
		// Deflate containing ObjectID -> REFUSED.
		defHeld := zlibBytes(append([]byte{0x00}, []byte(liveOID)...))
		reqDef := makeReq(defHeld, defHeld, models.TestRequestPart{Name: "header.Content-Encoding", Recorded: "deflate", Sent: "deflate"})
		if ds := decideOID(reqDef, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("Decide on deflate body holding ObjectID: got %s, want OutcomeRefused", oDescribe(ds))
		}
	})

	t.Run("(f) missing, truncated, corrupt, unknown-encoding, or non-ObjectID fail closed", func(t *testing.T) {
		// Missing / Unread request.
		unreadReq := &models.TestRequest{Test: "post-files-1", Unread: "its body is kept apart and could not be read"}
		if ds := decideOID(unreadReq, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("unread request: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Truncated (Content-Length disagrees with body length).
		truncReq := makeReq(plainBin, plainBin, models.TestRequestPart{
			Name: "header.Content-Length", Recorded: strconv.Itoa(len(plainBin) + 50), Sent: strconv.Itoa(len(plainBin) + 50),
		})
		if ds := decideOID(truncReq, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("truncated binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Corrupt gzip stream.
		corruptReq := makeReq([]byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad}, []byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad},
			models.TestRequestPart{Name: "header.Content-Encoding", Recorded: "gzip", Sent: "gzip"})
		if ds := decideOID(corruptReq, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("corrupt gzip body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Unknown Content-Encoding.
		unknownEnc := makeReq(plainBin, plainBin,
			models.TestRequestPart{Name: "header.Content-Encoding", Recorded: "x-custom-enc", Sent: "x-custom-enc"})
		if ds := decideOID(unknownEnc, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("unknown Content-Encoding: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Non-ObjectID string change on binary request still fails closed.
		cleanReq := makeReq(plainBin, plainBin)
		if ds := decideOID(cleanReq, "not-an-objectid-alpha", "not-an-objectid-beta"); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("non-ObjectID change with binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
		// Client-sent ObjectID in URL alongside clean binary body still refused.
		urlReq := &models.TestRequest{Test: "post-files-1", Parts: []models.TestRequestPart{
			{Name: "url", Recorded: "http://app/parse/files/" + recOID, Sent: "http://app/parse/files/" + recOID},
			{Name: "header.Content-Type", Recorded: "application/octet-stream", Sent: "application/octet-stream"},
			{Name: "body", Recorded: string(plainBin), Sent: string(plainBin)},
		}}
		if ds := decideOID(urlReq, recOID, liveOID); len(ds) != 1 || ds[0].Outcome != OutcomeRefused {
			t.Fatalf("ObjectID in URL with clean binary body: got %s, want OutcomeRefused", oDescribe(ds))
		}
	})
}
