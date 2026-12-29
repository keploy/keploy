package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// coldCacheAnswersEqual reports whether two recorded mocks carried equal
// answers (apart from values that move with the clock under clockEqual).
// Because the cold-cache noise guard exists to prevent another test's
// different answer from being learned as noise, equal answers mean nothing
// wrong can be learned and no finding should be emitted.
//
// Fail-closed: if either mock lacks a response, had its response spilled or
// truncated, or uses an uncompared/opaque answer representation that is not
// byte-identical, this returns false so the finding stays.
func coldCacheAnswersEqual(asked, own *Mock, clockEqual ColdCacheClockEqualFunc) bool {
	if asked == nil || own == nil {
		return false
	}
	if asked.HasSpilledResponse() || own.HasSpilledResponse() {
		return false
	}
	if asked.Spec.Fault != nil || own.Spec.Fault != nil {
		return false
	}
	askedAt := mockAnswerTimestamp(asked)
	ownAt := mockAnswerTimestamp(own)

	switch {
	case asked.Spec.PostgresV3 != nil || own.Spec.PostgresV3 != nil:
		return coldCachePostgresV3AnswersEqual(asked.Spec.PostgresV3, own.Spec.PostgresV3, askedAt, ownAt, clockEqual)
	case len(asked.Spec.PostgresResponsesV2) > 0 || len(own.Spec.PostgresResponsesV2) > 0:
		return len(asked.Spec.PostgresResponsesV2) > 0 && reflect.DeepEqual(asked.Spec.PostgresResponsesV2, own.Spec.PostgresResponsesV2)
	case len(asked.Spec.MySQLResponses) > 0 || len(own.Spec.MySQLResponses) > 0:
		return coldCacheMySQLAnswersEqual(asked.Spec.MySQLResponses, own.Spec.MySQLResponses, askedAt, ownAt, clockEqual)
	case asked.Spec.HTTPResp != nil || own.Spec.HTTPResp != nil:
		return coldCacheHTTPAnswersEqual(asked.Spec.HTTPResp, own.Spec.HTTPResp, askedAt, ownAt, clockEqual)
	case asked.Spec.HTTP2Resp != nil || own.Spec.HTTP2Resp != nil:
		return coldCacheHTTP2AnswersEqual(asked.Spec.HTTP2Resp, own.Spec.HTTP2Resp, askedAt, ownAt, clockEqual)
	case asked.Spec.GRPCResp != nil || own.Spec.GRPCResp != nil:
		return coldCacheGRPCAnswersEqual(asked.Spec.GRPCResp, own.Spec.GRPCResp, askedAt, ownAt, clockEqual)
	case len(asked.Spec.MongoResponses) > 0 || len(own.Spec.MongoResponses) > 0:
		return coldCacheMongoAnswersEqual(asked.Spec.MongoResponses, own.Spec.MongoResponses, askedAt, ownAt, clockEqual)
	case len(asked.Spec.GenericResponses) > 0 || len(own.Spec.GenericResponses) > 0:
		return coldCacheGenericAnswersEqual(asked.Kind, asked.Spec.GenericResponses, own.Spec.GenericResponses, askedAt, ownAt, clockEqual)
	default:
		return false
	}
}

func mockAnswerTimestamp(m *Mock) time.Time {
	if m == nil {
		return time.Time{}
	}
	if !m.Spec.ResTimestampMock.IsZero() {
		return m.Spec.ResTimestampMock
	}
	if !m.Spec.ReqTimestampMock.IsZero() {
		return m.Spec.ReqTimestampMock
	}
	if m.Spec.HTTPResp != nil && !m.Spec.HTTPResp.Timestamp.IsZero() {
		return m.Spec.HTTPResp.Timestamp
	}
	if m.Spec.HTTP2Resp != nil && !m.Spec.HTTP2Resp.Timestamp.IsZero() {
		return m.Spec.HTTP2Resp.Timestamp
	}
	if m.Spec.GRPCResp != nil && !m.Spec.GRPCResp.Timestamp.IsZero() {
		return m.Spec.GRPCResp.Timestamp
	}
	return time.Time{}
}

func coldCacheClockMatch(fieldName, aVal, bVal string, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if aVal == bVal {
		return true
	}
	if clockEqual == nil || askedAt.IsZero() || ownAt.IsZero() {
		return false
	}
	return clockEqual(fieldName, aVal, askedAt, bVal, ownAt)
}

func coldCachePostgresV3AnswersEqual(a, b *PostgresV3Spec, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == nil || b == nil || a.Query == nil || b.Query == nil || a.Query.Response == nil || b.Query.Response == nil {
		return false
	}
	ar, br := a.Query.Response, b.Query.Response
	if ar.CommandComplete != br.CommandComplete {
		return false
	}
	if (ar.Error == nil) != (br.Error == nil) {
		return false
	}
	if ar.Error != nil && *ar.Error != *br.Error {
		return false
	}
	if ar.CopyOut != nil || br.CopyOut != nil {
		if !reflect.DeepEqual(ar.CopyOut, br.CopyOut) {
			return false
		}
	}
	if ar.CopyIn != nil || br.CopyIn != nil {
		if !reflect.DeepEqual(ar.CopyIn, br.CopyIn) {
			return false
		}
	}
	if ar.FunctionCall != nil || br.FunctionCall != nil {
		if !reflect.DeepEqual(ar.FunctionCall, br.FunctionCall) {
			return false
		}
	}
	if len(ar.Notices) != len(br.Notices) || (len(ar.Notices) > 0 && !reflect.DeepEqual(ar.Notices, br.Notices)) {
		return false
	}
	if len(ar.Notifications) != len(br.Notifications) || (len(ar.Notifications) > 0 && !reflect.DeepEqual(ar.Notifications, br.Notifications)) {
		return false
	}
	if len(ar.RowDescription) != len(br.RowDescription) {
		return false
	}
	for i := range ar.RowDescription {
		if ar.RowDescription[i].Name != br.RowDescription[i].Name ||
			ar.RowDescription[i].TypeOID != br.RowDescription[i].TypeOID ||
			ar.RowDescription[i].Format != br.RowDescription[i].Format {
			return false
		}
	}
	if len(ar.Rows) != len(br.Rows) {
		return false
	}
	for r := range ar.Rows {
		if len(ar.Rows[r]) != len(br.Rows[r]) {
			return false
		}
		for c := range ar.Rows[r] {
			colName := ""
			if c < len(ar.RowDescription) {
				colName = ar.RowDescription[c].Name
			}
			if !coldCacheValueEqual(colName, ar.Rows[r][c].Value, br.Rows[r][c].Value, askedAt, ownAt, clockEqual) {
				return false
			}
		}
	}
	return true
}

func coldCacheMySQLAnswersEqual(a, b []mysql.Response, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		am, bm := a[i].Message, b[i].Message
		switch av := am.(type) {
		case *mysql.TextResultSet:
			bv, ok := bm.(*mysql.TextResultSet)
			if !ok || av == nil || bv == nil {
				return false
			}
			if av.ColumnCount != bv.ColumnCount || !coldCacheMySQLColumnsEqual(av.Columns, bv.Columns) || len(av.Rows) != len(bv.Rows) || !reflect.DeepEqual(av.FinalResponse, bv.FinalResponse) {
				return false
			}
			for r := range av.Rows {
				if av.Rows[r] == nil || bv.Rows[r] == nil || len(av.Rows[r].Values) != len(bv.Rows[r].Values) {
					return false
				}
				for c := range av.Rows[r].Values {
					colName := av.Rows[r].Values[c].Name
					if colName == "" && c < len(av.Columns) && av.Columns[c] != nil {
						colName = av.Columns[c].Name
					}
					if !coldCacheValueEqual(colName, av.Rows[r].Values[c].Value, bv.Rows[r].Values[c].Value, askedAt, ownAt, clockEqual) {
						return false
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			bv, ok := bm.(*mysql.BinaryProtocolResultSet)
			if !ok || av == nil || bv == nil {
				return false
			}
			if av.ColumnCount != bv.ColumnCount || !coldCacheMySQLColumnsEqual(av.Columns, bv.Columns) || len(av.Rows) != len(bv.Rows) || !reflect.DeepEqual(av.FinalResponse, bv.FinalResponse) {
				return false
			}
			for r := range av.Rows {
				if av.Rows[r] == nil || bv.Rows[r] == nil || len(av.Rows[r].Values) != len(bv.Rows[r].Values) {
					return false
				}
				for c := range av.Rows[r].Values {
					colName := av.Rows[r].Values[c].Name
					if colName == "" && c < len(av.Columns) && av.Columns[c] != nil {
						colName = av.Columns[c].Name
					}
					if !coldCacheValueEqual(colName, av.Rows[r].Values[c].Value, bv.Rows[r].Values[c].Value, askedAt, ownAt, clockEqual) {
						return false
					}
				}
			}
		default:
			if !reflect.DeepEqual(a[i], b[i]) {
				return false
			}
		}
	}
	return true
}

func coldCacheMySQLColumnsEqual(a, b []*mysql.ColumnDefinition41) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == nil || b[i] == nil {
			if a[i] != b[i] {
				return false
			}
			continue
		}
		if a[i].Name != b[i].Name || a[i].Type != b[i].Type || a[i].Flags != b[i].Flags {
			return false
		}
	}
	return true
}

func coldCacheHTTPAnswersEqual(a, b *HTTPResp, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == nil || b == nil {
		return false
	}
	if a.BodySkipped || b.BodySkipped || a.BodyUndecoded || b.BodyUndecoded || a.Binary != "" || b.Binary != "" || len(a.StreamBody) > 0 || len(b.StreamBody) > 0 {
		return false
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	if !coldCacheHeadersEqual(a.Header, b.Header, askedAt, ownAt, clockEqual) {
		return false
	}
	if len(a.BodyRaw) > 0 || len(b.BodyRaw) > 0 {
		return bytes.Equal(a.BodyRaw, b.BodyRaw) && a.Body == b.Body
	}
	return coldCacheTextOrJSONEqual("", a.Body, b.Body, askedAt, ownAt, clockEqual)
}

func coldCacheHTTP2AnswersEqual(a, b *HTTP2Resp, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == nil || b == nil {
		return false
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	if !coldCacheHeadersEqual(a.Headers, b.Headers, askedAt, ownAt, clockEqual) {
		return false
	}
	if !coldCacheHeadersEqual(a.Trailers, b.Trailers, askedAt, ownAt, clockEqual) {
		return false
	}
	return coldCacheTextOrJSONEqual("", a.Body, b.Body, askedAt, ownAt, clockEqual)
}

func coldCacheGRPCAnswersEqual(a, b *GrpcResp, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == nil || b == nil {
		return false
	}
	if a.BodySkipped || b.BodySkipped || a.OmittedMessages > 0 || b.OmittedMessages > 0 || a.NoMessages != b.NoMessages {
		return false
	}
	if !coldCacheHeadersEqual(a.Headers.PseudoHeaders, b.Headers.PseudoHeaders, askedAt, ownAt, clockEqual) ||
		!coldCacheHeadersEqual(a.Headers.OrdinaryHeaders, b.Headers.OrdinaryHeaders, askedAt, ownAt, clockEqual) ||
		!coldCacheHeadersEqual(a.Trailers.PseudoHeaders, b.Trailers.PseudoHeaders, askedAt, ownAt, clockEqual) ||
		!coldCacheHeadersEqual(a.Trailers.OrdinaryHeaders, b.Trailers.OrdinaryHeaders, askedAt, ownAt, clockEqual) {
		return false
	}
	if a.NoMessages {
		return true
	}
	if a.Body.CompressionFlag != b.Body.CompressionFlag ||
		!coldCacheTextOrJSONEqual("", a.Body.DecodedData, b.Body.DecodedData, askedAt, ownAt, clockEqual) {
		return false
	}
	if len(a.AdditionalMessages) != len(b.AdditionalMessages) {
		return false
	}
	for i := range a.AdditionalMessages {
		if a.AdditionalMessages[i].CompressionFlag != b.AdditionalMessages[i].CompressionFlag ||
			!coldCacheTextOrJSONEqual("", a.AdditionalMessages[i].DecodedData, b.AdditionalMessages[i].DecodedData, askedAt, ownAt, clockEqual) {
			return false
		}
	}
	return true
}

func coldCacheMongoAnswersEqual(a, b []MongoResponse, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		am, aok := a[i].Message.(*MongoOpMessage)
		bm, bok := b[i].Message.(*MongoOpMessage)
		if !aok || !bok || am == nil || bm == nil {
			if !reflect.DeepEqual(a[i].Message, b[i].Message) {
				return false
			}
			continue
		}
		if len(am.Sections) != len(bm.Sections) {
			return false
		}
		for s := range am.Sections {
			if !coldCacheTextOrJSONEqual("", am.Sections[s], bm.Sections[s], askedAt, ownAt, clockEqual) {
				return false
			}
		}
	}
	return true
}

func coldCacheGenericAnswersEqual(kind Kind, a, b []Payload, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i].Message) != len(b[i].Message) {
			return false
		}
		for j := range a[i].Message {
			if a[i].Message[j].Type != b[i].Message[j].Type {
				return false
			}
			if a[i].Message[j].Data == b[i].Message[j].Data {
				continue
			}
			if kind == REDIS {
				av, aok := decodeRESPSingleString(a[i].Message[j].Data)
				bv, bok := decodeRESPSingleString(b[i].Message[j].Data)
				if aok && bok && coldCacheTextOrJSONEqual("", av, bv, askedAt, ownAt, clockEqual) {
					continue
				}
			}
			return false
		}
	}
	return true
}

func decodeRESPSingleString(raw string) (string, bool) {
	if len(raw) < 3 || !strings.HasSuffix(raw, "\r\n") {
		return "", false
	}
	switch raw[0] {
	case '+':
		val := raw[1 : len(raw)-2]
		if strings.Contains(val, "\r\n") {
			return "", false
		}
		return val, true
	case '$':
		nl := strings.Index(raw, "\r\n")
		if nl < 2 {
			return "", false
		}
		n, err := strconv.Atoi(raw[1:nl])
		if err != nil || n < 0 {
			return "", false
		}
		body := raw[nl+2:]
		if len(body) != n+2 || !strings.HasSuffix(body, "\r\n") {
			return "", false
		}
		return body[:n], true
	default:
		return "", false
	}
}

func coldCacheHeadersEqual(a, b map[string]string, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	norm := func(h map[string]string) map[string]string {
		out := make(map[string]string, len(h))
		for k, v := range h {
			lk := strings.ToLower(strings.TrimSpace(k))
			switch lk {
			case "", "content-length", "connection", "keep-alive", "transfer-encoding":
				continue
			}
			out[lk] = strings.TrimSpace(v)
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, av := range na {
		bv, ok := nb[k]
		if !ok {
			return false
		}
		if av == bv {
			continue
		}
		if !coldCacheClockMatch(k, av, bv, askedAt, ownAt, clockEqual) {
			return false
		}
	}
	return true
}

func coldCacheTextOrJSONEqual(fieldName, a, b string, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == b {
		return true
	}
	ta, tb := strings.TrimSpace(a), strings.TrimSpace(b)
	if len(ta) > 0 && len(tb) > 0 && (ta[0] == '{' || ta[0] == '[') && ta[0] == tb[0] {
		var av, bv any
		da := json.NewDecoder(strings.NewReader(ta))
		da.UseNumber()
		db := json.NewDecoder(strings.NewReader(tb))
		db.UseNumber()
		if da.Decode(&av) == nil && db.Decode(&bv) == nil {
			var extraA, extraB any
			if errors.Is(da.Decode(&extraA), io.EOF) && errors.Is(db.Decode(&extraB), io.EOF) {
				return coldCacheValueEqual(fieldName, av, bv, askedAt, ownAt, clockEqual)
			}
		}
	}
	return coldCacheClockMatch(fieldName, a, b, askedAt, ownAt, clockEqual)
}

func coldCacheValueEqual(fieldName string, a, b any, askedAt, ownAt time.Time, clockEqual ColdCacheClockEqualFunc) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case time.Time:
		bv, ok := b.(time.Time)
		if !ok {
			return false
		}
		if av.Equal(bv) {
			return true
		}
		return coldCacheClockMatch(fieldName, av.Format(time.RFC3339Nano), bv.Format(time.RFC3339Nano), askedAt, ownAt, clockEqual)
	case string:
		bv, ok := b.(string)
		if !ok {
			return false
		}
		return coldCacheTextOrJSONEqual(fieldName, av, bv, askedAt, ownAt, clockEqual)
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		if av == bv {
			return true
		}
		if ai, aerr := av.Int64(); aerr == nil {
			if bi, berr := bv.Int64(); berr == nil {
				if ai == bi {
					return true
				}
				return coldCacheClockMatch(fieldName, strconv.FormatInt(ai, 10), strconv.FormatInt(bi, 10), askedAt, ownAt, clockEqual)
			}
		}
		if af, aerr := av.Float64(); aerr == nil {
			if bf, berr := bv.Float64(); berr == nil {
				return !math.IsNaN(af) && !math.IsNaN(bf) && af == bf
			}
		}
		return false
	case int, int8, int16, int32, int64:
		ai, _ := toInt64Value(a)
		bi, ok := toInt64Value(b)
		if !ok {
			return false
		}
		if ai == bi {
			return true
		}
		return coldCacheClockMatch(fieldName, strconv.FormatInt(ai, 10), strconv.FormatInt(bi, 10), askedAt, ownAt, clockEqual)
	case uint, uint8, uint16, uint32, uint64:
		au, _ := toUint64Value(a)
		bu, ok := toUint64Value(b)
		if !ok {
			return false
		}
		if au == bu {
			return true
		}
		return coldCacheClockMatch(fieldName, strconv.FormatUint(au, 10), strconv.FormatUint(bu, 10), askedAt, ownAt, clockEqual)
	case float32, float64:
		af, _ := toFloat64Value(a)
		bf, ok := toFloat64Value(b)
		if !ok {
			return false
		}
		return !math.IsNaN(af) && !math.IsNaN(bf) && af == bf
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case []byte:
		bv, ok := b.([]byte)
		return ok && bytes.Equal(av, bv)
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, valA := range av {
			valB, exists := bv[k]
			if !exists {
				return false
			}
			if !coldCacheValueEqual(k, valA, valB, askedAt, ownAt, clockEqual) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !coldCacheValueEqual(fieldName, av[i], bv[i], askedAt, ownAt, clockEqual) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func toInt64Value(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	default:
		return 0, false
	}
}

func toUint64Value(v any) (uint64, bool) {
	switch x := v.(type) {
	case uint:
		return uint64(x), true
	case uint8:
		return uint64(x), true
	case uint16:
		return uint64(x), true
	case uint32:
		return uint64(x), true
	case uint64:
		return x, true
	default:
		return 0, false
	}
}

func toFloat64Value(v any) (float64, bool) {
	switch x := v.(type) {
	case float32:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}
