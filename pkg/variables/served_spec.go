package variables

import (
	"encoding/base64"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// NoteServedSpec records every RFC 4122 v4 UUID present on the response side of
// spec (HTTP, HTTP/2, gRPC, MongoDB including $binary subtype "04", Postgres v2
// and v3, MySQL, and Generic/Redis/Kafka/Aerospike payloads) onto t as served
// by mockName. Safe for concurrent use; takes only t's own lock and only when
// at least one v4 UUID is actually found (zero allocations when none exist).
func (t *Table) NoteServedSpec(mockName string, spec *models.MockSpec) {
	if t == nil || mockName == "" || spec == nil {
		return
	}
	if t.specAlreadyNoted(mockName) {
		return
	}
	var found []string

	if r := spec.HTTPResp; r != nil {
		found = addServedText(found, r.Body)
		for _, v := range r.Header {
			found = addServedText(found, v)
		}
	}
	if r := spec.HTTP2Resp; r != nil {
		found = addServedText(found, r.Body)
		for _, v := range r.Headers {
			found = addServedText(found, v)
		}
		for _, v := range r.Trailers {
			found = addServedText(found, v)
		}
	}
	if r := spec.GRPCResp; r != nil {
		for _, v := range r.Headers.PseudoHeaders {
			found = addServedText(found, v)
		}
		for _, v := range r.Headers.OrdinaryHeaders {
			found = addServedText(found, v)
		}
		found = addServedText(found, r.Body.DecodedData)
		for i := range r.AdditionalMessages {
			found = addServedText(found, r.AdditionalMessages[i].DecodedData)
		}
	}
	for i := range spec.MongoResponses {
		switch msg := spec.MongoResponses[i].Message.(type) {
		case *models.MongoOpMessage:
			if msg != nil {
				for _, sec := range msg.Sections {
					found = addServedText(found, sec)
				}
			}
		case *models.MongoOpReply:
			if msg != nil {
				for _, doc := range msg.Documents {
					found = addServedText(found, doc)
				}
			}
		}
	}
	if pg := spec.PostgresV3; pg != nil && pg.Query != nil && pg.Query.Response != nil {
		resp := pg.Query.Response
		for _, row := range resp.Rows {
			for _, cell := range row {
				found = addServedAny(found, cell.Value)
			}
		}
		found = addServedText(found, resp.CommandComplete)
		if resp.CopyOut != nil {
			for _, chunk := range resp.CopyOut.Data {
				found = addServedBytes(found, chunk)
			}
		}
	}
	for i := range spec.PostgresResponsesV2 {
		found = addServedText(found, spec.PostgresResponsesV2[i].Payload)
		for j := range spec.PostgresResponsesV2[i].Packets {
			found = addServedAny(found, spec.PostgresResponsesV2[i].Packets[j].Message)
		}
	}
	for i := range spec.MySQLResponses {
		found = addServedText(found, spec.MySQLResponses[i].Payload)
		switch msg := spec.MySQLResponses[i].Message.(type) {
		case *mysql.TextResultSet:
			if msg != nil {
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					for _, col := range row.Values {
						found = addServedAny(found, col.Value)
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
						found = addServedAny(found, col.Value)
					}
				}
			}
		}
	}
	for i := range spec.GenericResponses {
		for j := range spec.GenericResponses[i].Message {
			m := spec.GenericResponses[i].Message[j]
			found = addServedText(found, m.Data)
			if strings.EqualFold(m.Type, "base64") && len(m.Data) >= 24 {
				if raw, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
					found = addServedBytes(found, raw)
				}
			}
		}
	}
	t.markSpecNoted(mockName, found)
}

func addServedText(dst []string, text string) []string {
	if len(text) < 24 {
		return dst
	}
	for _, u := range models.ExtractUUIDv4s(text) {
		dst = appendUnique(dst, u)
	}
	return dst
}

func addServedBytes(dst []string, raw []byte) []string {
	if len(raw) == 16 {
		if c, ok := models.FormatUUIDv4Bytes(raw); ok {
			return appendUnique(dst, c)
		}
	}
	if len(raw) >= 24 {
		return addServedText(dst, string(raw))
	}
	return dst
}

func addServedAny(dst []string, v any) []string {
	switch x := v.(type) {
	case string:
		return addServedText(dst, x)
	case []byte:
		return addServedBytes(dst, x)
	case models.PostgresV3CellRaw:
		return addServedBytes(dst, x.Bytes)
	case *models.PostgresV3CellRaw:
		if x != nil {
			return addServedBytes(dst, x.Bytes)
		}
	case []any:
		for _, elem := range x {
			dst = addServedAny(dst, elem)
		}
	case map[string]any:
		for _, elem := range x {
			dst = addServedAny(dst, elem)
		}
	}
	return dst
}

func appendUnique(dst []string, s string) []string {
	for _, have := range dst {
		if have == s {
			return dst
		}
	}
	return append(dst, s)
}
