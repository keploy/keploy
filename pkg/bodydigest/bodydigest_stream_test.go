package bodydigest

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"reflect"
	"testing"
)

func TestWireDigester_ApplyStreamedMatchesApplyAllAlgorithms(t *testing.T) {
	body := []byte("decoded body payload for bodydigest streaming parity test 1234567890")
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(body)
	_ = gw.Close()
	wire := gz.Bytes()

	md5Wire := md5.Sum(wire)
	sha1Wire := sha1.Sum(wire)
	sha256Wire := sha256.Sum256(wire)
	sha512Wire := sha512.Sum512(wire)
	crc32Wire := binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(wire))
	crc32cWire := binary.BigEndian.AppendUint32(nil, crc32.Checksum(wire, crc32C))
	crc64Wire := binary.BigEndian.AppendUint64(nil, crc64.Checksum(wire, crc64NVME))

	md5Body := md5.Sum(body)

	// Build a header set covering body-side + every wire-side algorithm/form.
	cases := []struct {
		name string
		hdr  map[string]string
	}{
		{
			name: "wire_content_md5_and_amz_checksums",
			hdr: map[string]string{
				"Content-MD5":              base64.StdEncoding.EncodeToString(md5Wire[:]),
				"X-Amz-Crc32":              fmt.Sprintf("%d", crc32.ChecksumIEEE(wire)),
				"X-Amz-Checksum-Crc32":     base64.StdEncoding.EncodeToString(crc32Wire),
				"X-Amz-Checksum-Crc32c":    base64.StdEncoding.EncodeToString(crc32cWire),
				"X-Amz-Checksum-Crc64nvme": base64.StdEncoding.EncodeToString(crc64Wire),
				"X-Amz-Checksum-Sha1":      base64.StdEncoding.EncodeToString(sha1Wire[:]),
				"X-Amz-Checksum-Sha256":    base64.StdEncoding.EncodeToString(sha256Wire[:]),
				"Digest":                   "sha-256=" + base64.StdEncoding.EncodeToString(sha256Wire[:]) + ", sha-512=" + base64.StdEncoding.EncodeToString(sha512Wire[:]) + ", sha=" + base64.StdEncoding.EncodeToString(sha1Wire[:]) + ", md5=" + base64.StdEncoding.EncodeToString(md5Wire[:]),
			},
		},
		{
			name: "etag_express_wire_and_body_md5",
			hdr: map[string]string{
				"Content-MD5": base64.StdEncoding.EncodeToString(md5Body[:]),
				"ETag":        fmt.Sprintf(`W/"%x-%s"`, len(wire), base64.StdEncoding.EncodeToString(sha1Wire[:])[:27]),
			},
		},
		{
			name: "etag_rack_wire",
			hdr: map[string]string{
				"ETag": `W/"` + hex.EncodeToString(sha256Wire[:])[:32] + `"`,
			},
		},
		{
			name: "etag_spring_wire",
			hdr: map[string]string{
				"ETag": `"0` + hex.EncodeToString(md5Wire[:]) + `"`,
			},
		},
		{
			name: "etag_hex_upper_wire",
			hdr: map[string]string{
				"ETag": `"` + fmt.Sprintf("%X", sha256Wire[:]) + `"`,
			},
		},
		{
			name: "body_only_returns_nil_digester",
			hdr: map[string]string{
				"Content-MD5": base64.StdEncoding.EncodeToString(md5Body[:]),
			},
		},
	}

	// Mutated payload/wire to verify recomputation matches Apply byte-for-byte.
	newBody := []byte("recomputed body payload after rewrite 9876543210")
	var newGz bytes.Buffer
	gw2 := gzip.NewWriter(&newGz)
	_, _ = gw2.Write(newBody)
	_ = gw2.Close()
	newWire := newGz.Bytes()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			note := Note(tc.hdr, body, wire)
			if note == "" {
				t.Fatalf("Note returned empty for %v", tc.hdr)
			}
			if tc.name == "body_only_returns_nil_digester" {
				if wd := NewWireDigester(note); wd != nil {
					t.Fatalf("expected nil WireDigester for body-only note %q", note)
				}
			}

			for _, chunkSize := range []int{1, 7, 64, len(newWire)} {
				wantHdr := make(http.Header, len(tc.hdr))
				gotHdr := make(http.Header, len(tc.hdr))
				for k, v := range tc.hdr {
					wantHdr[k] = []string{v}
					gotHdr[k] = []string{v}
				}
				Apply(note, wantHdr, string(newBody), string(newWire))

				wd := NewWireDigester(note)
				for off := 0; off < len(newWire); off += chunkSize {
					end := min(off+chunkSize, len(newWire))
					if wd != nil {
						if _, err := wd.Write(newWire[off:end]); err != nil {
							t.Fatalf("wd.Write: %v", err)
						}
					}
				}
				ApplyStreamed(note, gotHdr, newBody, len(newWire), wd)

				if !reflect.DeepEqual(wantHdr, gotHdr) {
					t.Fatalf("chunk=%d: ApplyStreamed mismatch\nwant: %v\ngot:  %v", chunkSize, wantHdr, gotHdr)
				}
			}
		})
	}
}
