package http

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type exactScaleStore struct {
	*consumedTestStore
	nonHTTPMocks []*models.Mock
	kindScans    atomic.Int64
	allScans     atomic.Int64
	httpDecodes  atomic.Int64
	otherDecodes atomic.Int64
}

func (s *exactScaleStore) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.kindScans.Add(1)
	if kind != models.HTTP {
		return true, nil
	}
	s.mu.Lock()
	ms := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	for _, m := range ms {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.httpDecodes.Add(1)
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}

func (s *exactScaleStore) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.allScans.Add(1)
	for _, m := range s.nonHTTPMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.otherDecodes.Add(1)
			return mc, nil
		}) {
			return true, nil
		}
	}
	s.mu.Lock()
	ms := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	for _, m := range ms {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.httpDecodes.Add(1)
			return mc, nil
		}) {
			return true, nil
		}
	}
	return true, nil
}

func buildMultipartUpload(boundary, metaField, filename string, pdfBytes []byte, swapOrder bool) (string, []byte) {
	metaPart := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"meta\"\r\n\r\n%s\r\n", boundary, metaField)
	filePart := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"doc\"; filename=\"%s\"\r\nContent-Type: application/pdf\r\n\r\n%s\r\n", boundary, filename, string(pdfBytes))
	var body string
	if swapOrder {
		body = filePart + metaPart + "--" + boundary + "--\r\n"
	} else {
		body = metaPart + filePart + "--" + boundary + "--\r\n"
	}
	return "multipart/form-data; boundary=" + boundary, []byte(body)
}

func TestExactCallElsewhere_MultipartAndPresignedS3_O1ZeroFullSetDecodes(t *testing.T) {
	const (
		nHTTPFiller = 200
		nNonHTTP    = 300
		nChanged    = 40
	)

	recCT, recBody := buildMultipartUpload("recBoundary111", "invoice-42", "report.pdf", []byte("%PDF-1.4\n%%CreationDate: 20260101000000\n"), false)
	recMultipart := &models.Mock{
		Name: "http-multipart-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://upload.local/v1/files",
				Header: map[string]string{
					"Host":         "upload.local",
					"Content-Type": recCT,
				},
				Body: string(recBody),
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}

	presignedBase := "https://s3.us-east-1.amazonaws.com/acme-bucket/reports/q4.pdf"
	recPresignedURL := presignedBase + "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260101%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20260101T000000Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&version=2"
	recPresigned := &models.Mock{
		Name: "http-presigned-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    recPresignedURL,
				Header: map[string]string{"Host": "s3.us-east-1.amazonaws.com"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}

	allHTTP := make([]*models.Mock, 0, nHTTPFiller+2)
	allHTTP = append(allHTTP, recMultipart, recPresigned)
	for i := 0; i < nHTTPFiller; i++ {
		allHTTP = append(allHTTP, mkDiffMock(
			fmt.Sprintf("http-filler-%d", i),
			"POST",
			fmt.Sprintf("http://api.local/items/%d", i),
			"application/json",
			fmt.Sprintf(`{"id":%d}`, i),
			nil,
		))
	}
	nonHTTP := make([]*models.Mock, 0, nNonHTTP)
	for i := 0; i < nNonHTTP; i++ {
		nonHTTP = append(nonHTTP, &models.Mock{
			Name: fmt.Sprintf("pg-mock-%d", i),
			Kind: models.PostgresV2,
		})
	}

	base := newConsumedTestStore(true)
	base.allMocks = allHTTP
	st := &exactScaleStore{
		consumedTestStore: base,
		nonHTTPMocks:      nonHTTP,
	}
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	// 1. Repeated changed multipart PDF uploads (new boundary + new PDF bytes):
	//    must return false in O(1) after the single one-time HTTP snapshot build,
	//    with ZERO non-HTTP decodes and ZERO RangeAllRecordedSet scans.
	uploadURL, err := url.Parse("http://upload.local/v1/files")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < nChanged; i++ {
		ct, body := buildMultipartUpload(
			fmt.Sprintf("liveBoundary-%d", i),
			"invoice-42",
			"report.pdf",
			[]byte(fmt.Sprintf("%%PDF-1.4\n%%%%CreationDate: 20261226000%03d\n", i)),
			false,
		)
		in := &req{
			method: "POST",
			url:    uploadURL,
			header: http.Header{"Host": {"upload.local"}, "Content-Type": {ct}},
			body:   body,
		}
		if h.hasExactCallElsewhereInSet(ctx, in, destination{host: "upload.local"}, st, strictNoise{}) {
			t.Fatalf("changed multipart PDF upload %d falsely matched recorded set", i)
		}
	}
	if got := st.allScans.Load(); got != 0 {
		t.Fatalf("RangeAllRecordedSet scans = %d, want 0", got)
	}
	if got := st.otherDecodes.Load(); got != 0 {
		t.Fatalf("non-HTTP decodes = %d, want 0", got)
	}
	if got := st.kindScans.Load(); got != 1 {
		t.Fatalf("RangeRecordedSet(HTTP) scans after %d changed multipart uploads = %d, want 1", nChanged, got)
	}
	if got := st.httpDecodes.Load(); got != int64(len(allHTTP)) {
		t.Fatalf("HTTP decodes after %d changed multipart uploads = %d, want %d (one-time snapshot only)", nChanged, got, len(allHTTP))
	}

	// 2. Identical multipart upload with a DIFFERENT boundary and swapped
	//    multipart/form-data field order MUST still be found as an exact match
	//    and only decode the single targeted candidate mock.
	sameCT, sameBody := buildMultipartUpload("brandNewBoundary999", "invoice-42", "report.pdf", []byte("%PDF-1.4\n%%CreationDate: 20260101000000\n"), true)
	sameIn := &req{
		method: "POST",
		url:    uploadURL,
		header: http.Header{"Host": {"upload.local"}, "Content-Type": {sameCT}},
		body:   sameBody,
	}
	beforeDecodes := st.httpDecodes.Load()
	if !h.hasExactCallElsewhereInSet(ctx, sameIn, destination{host: "upload.local"}, st, strictNoise{}) {
		t.Fatal("identical multipart parts with different boundary/field order must still match recorded set")
	}
	if delta := st.httpDecodes.Load() - beforeDecodes; delta != 1 {
		t.Fatalf("targeted multipart match decoded %d HTTP mocks, want 1", delta)
	}

	// 3. Changed presigned SigV4 S3 URL (different version query param) returns
	//    false with ZERO extra decodes.
	changedS3URL, err := url.Parse(presignedBase + "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAOTHERKEY00000000%2F20261226%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261226T120000Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb&version=3")
	if err != nil {
		t.Fatal(err)
	}
	beforeDecodes = st.httpDecodes.Load()
	for i := 0; i < nChanged; i++ {
		in := &req{
			method: "GET",
			url:    changedS3URL,
			header: http.Header{"Host": {"s3.us-east-1.amazonaws.com"}},
		}
		if h.hasExactCallElsewhereInSet(ctx, in, destination{host: "s3.us-east-1.amazonaws.com"}, st, strictNoise{}) {
			t.Fatalf("changed presigned S3 URL %d falsely matched recorded set", i)
		}
	}
	if delta := st.httpDecodes.Load() - beforeDecodes; delta != 0 {
		t.Fatalf("changed presigned S3 URLs caused %d extra HTTP decodes, want 0", delta)
	}

	// 4. Identical presigned SigV4 S3 URL with rotated signature/date/keyID/token
	//    MUST still match and decode only 1 candidate.
	rotatedS3URL, err := url.Parse(presignedBase + "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=ASIAFRESHKEY11111111%2F20261226%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261226T130000Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Security-Token=FwoGZXIvYXdzE&X-Amz-Signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc&version=2")
	if err != nil {
		t.Fatal(err)
	}
	beforeDecodes = st.httpDecodes.Load()
	inRot := &req{
		method: "GET",
		url:    rotatedS3URL,
		header: http.Header{"Host": {"s3.us-east-1.amazonaws.com"}},
	}
	if !h.hasExactCallElsewhereInSet(ctx, inRot, destination{host: "s3.us-east-1.amazonaws.com"}, st, strictNoise{}) {
		t.Fatal("rotated presigned SigV4 S3 URL with same scope and query must match recorded set")
	}
	if delta := st.httpDecodes.Load() - beforeDecodes; delta != 1 {
		t.Fatalf("targeted presigned S3 match decoded %d HTTP mocks, want 1", delta)
	}
	if got := st.allScans.Load(); got != 0 {
		t.Fatalf("RangeAllRecordedSet scans at end = %d, want 0", got)
	}
}
