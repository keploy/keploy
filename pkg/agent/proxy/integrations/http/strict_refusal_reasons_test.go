package http

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// TestRefusalsHaveAReason runs 20,000 fixed-seed generated HTTP requests across
// every HTTP body and URL shape:
//  1. Changing only app-made or Unclear places produces ZERO refusals across
//     all 20,000 generated requests.
//  2. Changing one field that dynamicval judges Different (or one closed
//     structural property: method, path_shape, missing_or_extra_key,
//     item_count, meaning_header) is refused with that exact closed reason and
//     place.
func TestRefusalsHaveAReason(t *testing.T) {
	const totalSeeds = 20000
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	nowAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := dynamicval.Options{
		RecordedAt: recAt,
		Now:        nowAt,
	}
	n := strictNoise{}

	mkUUID := func(rng *rand.Rand) string {
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
			rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0x0fff, rng.Uint32()&0x0fff, rng.Uint64()&0xffffffffffff)
	}
	mkHex := func(rng *rand.Rand, nBytes int) string {
		const hexChars = "0123456789abcdef"
		b := make([]byte, nBytes*2)
		for i := range b {
			b[i] = hexChars[rng.Intn(16)]
		}
		return string(b)
	}
	mkPair := func(method, rawURL, ct, recBody, liveURL, liveCT, liveBody string, recExtraHdr, liveExtraHdr map[string]string) (*models.Mock, *req, []strictField) {
		rHdr := map[string]string{"Host": "api.local"}
		if ct != "" {
			rHdr["Content-Type"] = ct
		}
		for k, v := range recExtraHdr {
			rHdr[k] = v
		}
		lHdr := make(nethttp.Header)
		lHdr.Set("Host", "api.local")
		if liveCT != "" {
			lHdr.Set("Content-Type", liveCT)
		}
		for k, v := range liveExtraHdr {
			lHdr.Set(k, v)
		}
		m := &models.Mock{
			Name: "gen-mock",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    rawURL,
					Header: rHdr,
					Body:   recBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
				ReqTimestampMock: recAt,
			},
		}
		u, err := url.Parse(liveURL)
		if err != nil {
			t.Fatalf("parse liveURL %q: %v", liveURL, err)
		}
		in := &req{
			method: method,
			url:    u,
			header: lHdr,
			body:   []byte(liveBody),
		}
		live := destination{host: "api.local"}
		diffs := strictDiff(ctx, in, live, m, n)
		return m, in, diffs
	}

	rng := rand.New(rand.NewSource(20261225))
	const shapeCount = 13

	for i := 0; i < totalSeeds; i++ {
		uRec := mkUUID(rng)
		uLive := mkUUID(rng)
		hRec := mkHex(rng, 16)
		hLive := mkHex(rng, 16)
		tsRec := recAt.Add(time.Duration(rng.Intn(3600)) * time.Second).Format(time.RFC3339)
		tsLive := nowAt.Add(time.Duration(rng.Intn(3600)) * time.Second).Format(time.RFC3339)
		shape := i % shapeCount

		var (
			m     *models.Mock
			in    *req
			diffs []strictField
		)
		switch shape {
		case 0: // JSON object with UUID, timestamp, dynamic map key, nested stringified JSON
			recB := fmt.Sprintf(`{"id":%q,"at":%q,"amount":100,"meta":"{\"trace\":\"%s\",\"ok\":true}","tags":{%q:"active"}}`, uRec, tsRec, uRec, "k_"+hRec)
			liveB := fmt.Sprintf(`{"tags":{%q:"active"},"meta":"{\"ok\":true,\"trace\":\"%s\"}","amount":100,"at":%q,"id":%q}`, "k_"+hLive, uLive, tsLive, uLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/orders/"+uRec, "application/json", recB, "/v1/orders/"+uLive, "application/json", liveB, nil, nil)
		case 1: // JSON batch array shuffled with dynamic IDs
			uRec2, uLive2 := mkUUID(rng), mkUUID(rng)
			recB := fmt.Sprintf(`{"items":[{"id":%q,"v":1},{"id":%q,"v":2}]}`, uRec, uRec2)
			liveB := fmt.Sprintf(`{"items":[{"id":%q,"v":2},{"id":%q,"v":1}]}`, uLive2, uLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/batch", "application/json", recB, "/v1/batch", "application/json", liveB, nil, nil)
		case 2: // Form-urlencoded with dynamic key and reordered fields (or unparseable ';')
			if i%20 == 2 {
				recB := "a=1;b=" + uRec
				liveB := "a=1;b=" + uLive
				m, in, diffs = mkPair(nethttp.MethodPost, "/v1/form-semi", "application/x-www-form-urlencoded", recB, "/v1/form-semi", "application/x-www-form-urlencoded", liveB, nil, nil)
			} else {
				recB := fmt.Sprintf("alpha=one&items[%s]=2&ts=%s", uRec, url.QueryEscape(tsRec))
				liveB := fmt.Sprintf("ts=%s&items[%s]=2&alpha=one", url.QueryEscape(tsLive), uLive)
				m, in, diffs = mkPair(nethttp.MethodPost, "/v1/form", "application/x-www-form-urlencoded", recB, "/v1/form", "application/x-www-form-urlencoded", liveB, nil, nil)
			}
		case 3: // Multipart/form-data reordered + Content-Length part header + dynamic filename
			recB := fmt.Sprintf("--b1\r\nContent-Disposition: form-data; name=\"orderId\"\r\nContent-Length: %d\r\n\r\n%s\r\n--b1\r\nContent-Disposition: form-data; name=\"file\"; filename=\"inv-%s.pdf\"\r\nContent-Type: application/pdf\r\nContent-Length: 10\r\n\r\n%%PDF-1.4\x00\x01\r\n--b1--\r\n", len(uRec), uRec, uRec)
			liveB := fmt.Sprintf("--b2\r\nContent-Disposition: form-data; name=\"file\"; filename=\"inv-%s.pdf\"\r\nContent-Type: application/pdf\r\nContent-Length: 12\r\n\r\n%%PDF-1.4\x00\x02\x03\x04\r\n--b2\r\nContent-Disposition: form-data; name=\"orderId\"\r\nContent-Length: %d\r\n\r\n%s\r\n--b2--\r\n", uLive, len(uLive), uLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/upload", "multipart/form-data; boundary=b1", recB, "/v1/upload", "multipart/form-data; boundary=b2", liveB, nil, nil)
		case 4: // XML with ISO-8859-1 declaration and dynamic ID/timestamp
			recB := fmt.Sprintf(`<?xml version="1.0" encoding="ISO-8859-1"?><req id="%s"><at>%s</at><note>ok&nbsp;1</note></req>`, uRec, tsRec)
			liveB := fmt.Sprintf(`<?xml version="1.0" encoding="ISO-8859-1"?><req id="%s"><at>%s</at><note>ok&nbsp;1</note></req>`, uLive, tsLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/soap", "application/xml", recB, "/v1/soap", "application/xml", liveB, nil, nil)
		case 5: // Plain text with OTP / metrics / email link (Unclear as whole text)
			recB := fmt.Sprintf("Order of 24 December 2026 code %06d link https://app.example.com/#/verify?token=%s", 100000+(i%899999), uRec)
			liveB := fmt.Sprintf("Order of 25 December 2026 code %06d link https://app.example.com/#/verify?token=%s", 100000+((i+777)%899999), uLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/mail", "text/plain", recB, "/v1/mail", "text/plain", liveB, nil, nil)
		case 6: // NDJSON bulk lines with dynamic IDs
			recB := fmt.Sprintf("{\"index\":{\"_id\":%q}}\n{\"ts\":%q,\"kind\":\"ev\"}\n", uRec, tsRec)
			liveB := fmt.Sprintf("{\"index\":{\"_id\":%q}}\n{\"kind\":\"ev\",\"ts\":%q}\n", uLive, tsLive)
			m, in, diffs = mkPair(nethttp.MethodPost, "/_bulk", "application/x-ndjson", recB, "/_bulk", "application/x-ndjson", liveB, nil, nil)
		case 7: // AWS-chunked unsigned-trailer JSON upload
			pRec := fmt.Sprintf(`{"id":%q,"at":%q}`, uRec, tsRec)
			pLive := fmt.Sprintf(`{"id":%q,"at":%q}`, uLive, tsLive)
			recB := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:aaaa==\r\n\r\n", len(pRec), pRec)
			liveB := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:bbbb==\r\n\r\n", len(pLive), pLive)
			hdr := map[string]string{"Content-Encoding": "aws-chunked"}
			m, in, diffs = mkPair(nethttp.MethodPut, "/bucket/doc.json", "application/json", recB, "/bucket/doc.json", "application/json", liveB, hdr, hdr)
		case 8: // Query with plain sig + timestamp + body URL with fragment/newline
			recURL := fmt.Sprintf("/v1/listings?apikey=K&ts=%d&sig=%s", recAt.Unix(), hRec)
			liveURL := fmt.Sprintf("/v1/listings?sig=%s&apikey=K&ts=%d", hLive, nowAt.Unix())
			recB, _ := json.Marshal(map[string]string{"text": "https://ci.example.com/builds/" + uRec + "\nBuild passed"})
			liveB, _ := json.Marshal(map[string]string{"text": "https://ci.example.com/builds/" + uLive + "\nBuild passed"})
			m, in, diffs = mkPair(nethttp.MethodPost, recURL, "application/json", string(recB), liveURL, "application/json", string(liveB), nil, nil)
		case 9: // S3 CopyObject with dynamic X-Amz-Copy-Source + binary body
			recCS := map[string]string{"X-Amz-Copy-Source": "bucket/tmp/" + uRec + ".pdf?versionId=" + hRec}
			liveCS := map[string]string{"X-Amz-Copy-Source": "bucket/tmp/" + uLive + ".pdf?versionId=" + hLive}
			m, in, diffs = mkPair(nethttp.MethodPut, "/bucket/final/"+uRec+".pdf", "application/pdf", "%PDF-1.4\x00"+hRec, "/bucket/final/"+uLive+".pdf", "application/pdf", "%PDF-1.4\x00"+hLive, recCS, liveCS)
		case 10: // Signed S3 download URL to fresh file name in JSON body with varying signing-time distance
			sigRec := fmt.Sprintf("%032x%032x", rng.Uint64(), rng.Uint64())
			sigLive := fmt.Sprintf("%032x%032x", rng.Uint64(), rng.Uint64())
			liveSignAt := nowAt.Add(-time.Duration(i%45) * time.Minute)
			if i%2 == 0 {
				liveSignAt = liveSignAt.Truncate(time.Hour)
			}
			recURL := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
				uRec, recAt.Format("20060102"), recAt.Format("20060102T150405Z"), sigRec)
			liveURL := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
				uLive, liveSignAt.Format("20060102"), liveSignAt.Format("20060102T150405Z"), sigLive)
			recB, _ := json.Marshal(map[string]string{"download_url": recURL})
			liveB, _ := json.Marshal(map[string]string{"download_url": liveURL})
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/notify", "application/json", string(recB), "/v1/notify", "application/json", string(liveB), nil, nil)
		case 11: // Reordered URL query params + prose ending in " elements"
			recB, _ := json.Marshal(map[string]string{
				"link": "https://app.example.com/items?a=1&b=2",
				"text": fmt.Sprintf("Indexed %d elements", 100+(i%500)),
			})
			liveB, _ := json.Marshal(map[string]string{
				"link": "https://app.example.com/items?b=2&a=1",
				"text": fmt.Sprintf("Indexed %d elements", 101+((i+7)%500)),
			})
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/index-report", "application/json", string(recB), "/v1/index-report", "application/json", string(liveB), nil, nil)
		case 12: // Small protobuf octet-stream (one side UTF-8, one side binary)
			recB := fmt.Sprintf("\x08%c\x12\x04test", byte(1+(i%120)))
			liveB := fmt.Sprintf("\x08\xff\xfe\x12\x04test%c", byte(0x80+(i%120)))
			m, in, diffs = mkPair(nethttp.MethodPost, "/v1/pb", "application/octet-stream", recB, "/v1/pb", "application/octet-stream", liveB, nil, nil)
		}

		if len(diffs) == 0 {
			continue
		}
		_, res := evalCandidateDynamicDiffsWithResult(ctx, in, in.url.Path, in.url.RawQuery, in.url.Query(), m, n, diffs, opts, dynamicBindingSnapshot{})
		if res.kind == dynDifferent {
			t.Fatalf("seed %d (shape %d) refused unexpectedly: reason=%s place=%q", i, shape, res.reason, res.place)
		}
	}

	// Verify each closed refusal reason is reported with exact (reason, place).
	refusalCases := []struct {
		name       string
		m          *models.Mock
		in         *req
		diffs      []strictField
		wantReason dynRefusalReason
		wantPlace  string
	}{
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodPost, "/v1/orders", "application/json", `{"amount":100}`, "/v1/orders", "application/json", `{"amount":250}`, nil, nil)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"dynamicval_different_amount", m, in, diffs, refuseDynamicValDifferent, "body.amount"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodGet, "/v1/users/alice", "", "", "/v1/users/bob", "", "", nil, nil)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"dynamicval_different_path_word", m, in, diffs, refuseDynamicValDifferent, "path"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodGet, "/v1/a/b", "", "", "/v1/a/b/c", "", "", nil, nil)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"path_shape_segment_count", m, in, diffs, refusePathShape, "path"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodPost, "/v1/items", "application/json", `{"a":1,"b":2}`, "/v1/items", "application/json", `{"a":1}`, nil, nil)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"missing_or_extra_json_key", m, in, diffs, refuseMissingOrExtraKey, "body"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodPost, "/v1/arr", "application/json", `{"ids":[1,2]}`, "/v1/arr", "application/json", `{"ids":[1,2,3]}`, nil, nil)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"item_count_array", m, in, diffs, refuseItemCount, "body.ids"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodGet, "/v1/file", "", "", "/v1/file", "", "",
				map[string]string{"Range": "bytes=0-100"}, map[string]string{"Range": "bytes=101-200"})
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"meaning_header_range", m, in, diffs, refuseMeaningHeader, "header.range"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, _ := mkPair(nethttp.MethodGet, "/v1/orders", "", "", "/v1/orders", "", "", nil, nil)
			in.method = nethttp.MethodPost
			diffs := strictDiff(ctx, in, liveDestination(ctx, in), m, n)
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"method_mismatch", m, in, diffs, refuseMethod, "method"}
		}(),
		func() struct {
			name       string
			m          *models.Mock
			in         *req
			diffs      []strictField
			wantReason dynRefusalReason
			wantPlace  string
		} {
			m, in, diffs := mkPair(nethttp.MethodPut, "/bucket/final", "", "", "/bucket/final", "", "",
				map[string]string{"X-Amz-Copy-Source": "/bucket/a"}, map[string]string{"X-Amz-Copy-Source": "/bucket/b"})
			return struct {
				name       string
				m          *models.Mock
				in         *req
				diffs      []strictField
				wantReason dynRefusalReason
				wantPlace  string
			}{"copy_source_static_key_different", m, in, diffs, refuseDynamicValDifferent, "header.x-amz-copy-source"}
		}(),
	}

	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.diffs) == 0 {
				t.Fatalf("expected strictDiff to report a difference for %s", tc.name)
			}
			_, res := evalCandidateDynamicDiffsWithResult(ctx, tc.in, tc.in.url.Path, tc.in.url.RawQuery, tc.in.url.Query(), tc.m, n, tc.diffs, opts, dynamicBindingSnapshot{})
			if res.kind != dynDifferent {
				t.Fatalf("%s: got kind=%v, want dynDifferent", tc.name, res.kind)
			}
			if res.reason != tc.wantReason {
				t.Fatalf("%s: got reason=%s, want %s (place=%q)", tc.name, res.reason, tc.wantReason, res.place)
			}
			if !strings.HasPrefix(res.place, tc.wantPlace) {
				t.Fatalf("%s: got place=%q, want prefix %q", tc.name, res.place, tc.wantPlace)
			}
		})
	}
}
