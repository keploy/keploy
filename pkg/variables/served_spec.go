package variables

import (
	"encoding/base64"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// maxRawBinaryUUIDScanBytes caps the sliding 16-byte raw binary UUID scan on
// arbitrary byte payloads (such as Generic base64 frames or Postgres raw cells)
// so large binary blobs do not stall the serve path while message frames
// carrying embedded binary UUIDs are scanned completely.
const maxRawBinaryUUIDScanBytes = 64 * 1024

// NoteServedSpec records every RFC 4122 v4 UUID present on the response side of
// spec (HTTP, HTTP/2, gRPC, MongoDB OP_MSG/OP_REPLY including $binary subtypes
// 03/04, Postgres v3, MySQL text/binary rows, and Generic text/base64 payloads)
// onto t as served by mockName. Safe for concurrent use; takes t's lock once to
// check the per-set memo and once to record the memo and any extracted UUIDs,
// skipping re-scans of already-noted mock names within the same set.
func (t *Table) NoteServedSpec(mockName string, spec *models.MockSpec) {
	if t == nil || mockName == "" || spec == nil {
		return
	}
	setGen, done := t.specAlreadyNoted(mockName)
	if done {
		return
	}

	var found []string
	var seen map[string]struct{}
	emit := func(canon string) bool {
		switch len(found) {
		case 0:
			found = append(found, canon)
		case 1:
			if found[0] == canon {
				return true
			}
			seen = map[string]struct{}{found[0]: {}, canon: {}}
			found = append(found, canon)
		default:
			if _, ok := seen[canon]; ok {
				return true
			}
			seen[canon] = struct{}{}
			found = append(found, canon)
		}
		return true
	}

	if r := spec.HTTPResp; r != nil {
		scanServedText(r.Body, emit)
		for _, v := range r.Header {
			scanServedText(v, emit)
		}
	}
	if r := spec.HTTP2Resp; r != nil {
		scanServedText(r.Body, emit)
		for _, v := range r.Headers {
			scanServedText(v, emit)
		}
		for _, v := range r.Trailers {
			scanServedText(v, emit)
		}
	}
	if r := spec.GRPCResp; r != nil {
		for _, v := range r.Headers.PseudoHeaders {
			scanServedText(v, emit)
		}
		for _, v := range r.Headers.OrdinaryHeaders {
			scanServedText(v, emit)
		}
		scanServedText(r.Body.DecodedData, emit)
		for i := range r.AdditionalMessages {
			scanServedText(r.AdditionalMessages[i].DecodedData, emit)
		}
	}
	for i := range spec.MongoResponses {
		switch msg := spec.MongoResponses[i].Message.(type) {
		case *models.MongoOpMessage:
			if msg != nil {
				for _, sec := range msg.Sections {
					scanServedText(sec, emit)
				}
			}
		case *models.MongoOpReply:
			if msg != nil {
				for _, doc := range msg.Documents {
					scanServedText(doc, emit)
				}
			}
		}
	}
	if pg := spec.PostgresV3; pg != nil && pg.Query != nil && pg.Query.Response != nil {
		resp := pg.Query.Response
		for _, row := range resp.Rows {
			for _, cell := range row {
				scanServedAny(cell.Value, emit)
			}
		}
		scanServedText(resp.CommandComplete, emit)
		if resp.CopyOut != nil {
			for _, chunk := range resp.CopyOut.Data {
				scanServedBytes(chunk, emit)
			}
		}
	}
	for i := range spec.MySQLResponses {
		scanServedText(spec.MySQLResponses[i].Payload, emit)
		switch msg := spec.MySQLResponses[i].Message.(type) {
		case *mysql.TextResultSet:
			if msg != nil {
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					for _, col := range row.Values {
						scanServedAny(col.Value, emit)
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil {
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					for _, col := range row.Values {
						scanServedAny(col.Value, emit)
					}
				}
			}
		}
	}
	for i := range spec.GenericResponses {
		for j := range spec.GenericResponses[i].Message {
			m := spec.GenericResponses[i].Message[j]
			scanServedText(m.Data, emit)
			if strings.EqualFold(m.Type, "base64") && len(m.Data) >= 24 {
				if raw, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
					scanServedBytes(raw, emit)
				}
			}
		}
	}
	t.markSpecNoted(setGen, mockName, found)
}

func scanServedText(text string, emit func(string) bool) {
	if len(text) < 24 {
		return
	}
	models.ScanUUIDv4s(text, emit)
}

func scanServedBytes(raw []byte, emit func(string) bool) {
	if len(raw) >= 16 && len(raw) <= maxRawBinaryUUIDScanBytes {
		for i := 0; i+16 <= len(raw); i++ {
			if raw[i+8]&0xc0 == 0x80 && raw[i+6]&0xf0 == 0x40 {
				if c, ok := models.FormatUUIDv4Bytes(raw[i : i+16]); ok {
					emit(c)
				}
			}
		}
	}
	if len(raw) >= 24 {
		models.ScanUUIDv4s(string(raw), emit)
	}
}

func scanServedAny(v any, emit func(string) bool) {
	switch x := v.(type) {
	case string:
		scanServedText(x, emit)
	case []byte:
		scanServedBytes(x, emit)
	case models.PostgresV3CellRaw:
		scanServedBytes(x.Bytes, emit)
	case *models.PostgresV3CellRaw:
		if x != nil {
			scanServedBytes(x.Bytes, emit)
		}
	case []any:
		for _, elem := range x {
			scanServedAny(elem, emit)
		}
	case map[string]any:
		for _, elem := range x {
			scanServedAny(elem, emit)
		}
	}
}
