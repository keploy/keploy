package http

import (
	"context"
	"encoding/base64"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type shrinkingWritesDb struct {
	*mockMemDb
	gen uint64
}

func (d *shrinkingWritesDb) DeleteFilteredMock(m models.Mock) bool {
	for i, cur := range d.mocks {
		if cur != nil && cur.Name == m.Name {
			d.mocks = append(d.mocks[:i], d.mocks[i+1:]...)
			d.gen++
			return true
		}
	}
	return false
}
func (d *shrinkingWritesDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.mocks, nil
}
func (d *shrinkingWritesDb) GetSessionMocks() ([]*models.Mock, error) { return nil, nil }
func (d *shrinkingWritesDb) ExactMatchingArmed() bool                 { return true }
func (d *shrinkingWritesDb) DeclaresSources() bool                    { return false }
func (d *shrinkingWritesDb) StagingGeneration() uint64 {
	return d.gen
}
func (d *shrinkingWritesDb) StagingGenerationByKind(models.Kind) uint64 {
	return d.gen
}
func (d *shrinkingWritesDb) MockSpent(string) bool { return false }

// TestStrictHTTP_2000WritesFixedAndRenewedLoginJudgesOnePerCall verifies that
// 2,000 sequential POST writes with either a fixed bearer token or a renewed
// JWT for the same user judge at most one candidate per call and finish in
// linear time.
func TestStrictHTTP_2000WritesFixedAndRenewedLoginJudgesOnePerCall(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	recPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user-42","exp":1766570400}`))
	livePay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user-42","exp":1766656800}`))
	recJWT := "Bearer " + hdr + "." + recPay + ".recSig0123456789abcdef0123456789"
	liveJWT := "Bearer " + hdr + "." + livePay + ".liveSig9876543210fedcba987654321"

	cases := []struct {
		name     string
		recAuth  string
		liveAuth string
	}{
		{name: "fixed_bearer", recAuth: "Bearer fixed-user-token-abc", liveAuth: "Bearer fixed-user-token-abc"},
		{name: "renewed_same_user_jwt", recAuth: recJWT, liveAuth: liveJWT},
	}

	const nCalls = 2000
	baseTS := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	parsedURL, _ := url.Parse("http://api.local/v1/orders")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := New(zap.NewNop()).(*HTTP)
			mocks := make([]*models.Mock, nCalls)
			for i := 0; i < nCalls; i++ {
				recBody := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-%012d","ts":%d,"amount":100,"sku":"book"}`, i, baseTS.Unix()+int64(i))
				respBody := fmt.Sprintf(`{"order":%d}`, i)
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("w-%d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "HttpClient", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						HTTPReq: &models.HTTPReq{
							Method:     models.Method(nethttp.MethodPost),
							ProtoMajor: 1, ProtoMinor: 1,
							URL: "http://api.local/v1/orders",
							Header: map[string]string{
								"Host":           "api.local",
								"Authorization":  tc.recAuth,
								"Content-Type":   "application/json",
								"Content-Length": strconv.Itoa(len(recBody)),
							},
							Body: recBody,
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1,
							Header: map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respBody))},
							Body:   respBody,
						},
						ReqTimestampMock: baseTS.Add(time.Duration(i) * time.Millisecond),
						ResTimestampMock: baseTS.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
				}
				m.DeriveLifetime()
				mocks[i] = m
			}
			db := &shrinkingWritesDb{
				mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true},
				gen:       1,
			}
			beforeJudged := strictDynamicJudged.Load()
			start := time.Now()
			for i := 0; i < nCalls; i++ {
				liveBody := fmt.Sprintf(`{"request_id":"22222222-2222-4222-8222-%012d","ts":%d,"amount":100,"sku":"book"}`, i, baseTS.Unix()+10000+int64(i))
				in := &req{
					method: nethttp.MethodPost,
					url:    parsedURL,
					header: nethttp.Header{
						"Host":           {"api.local"},
						"Authorization":  {tc.liveAuth},
						"Content-Type":   {"application/json"},
						"Content-Length": {strconv.Itoa(len(liveBody))},
					},
					body: []byte(liveBody),
				}
				ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
				if err != nil || !ok || stub == nil {
					t.Fatalf("call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
				}
				want := fmt.Sprintf(`{"order":%d}`, i)
				if stub.Spec.HTTPResp.Body != want {
					t.Fatalf("call %d served %q, want %q", i, stub.Spec.HTTPResp.Body, want)
				}
			}
			elapsed := time.Since(start)
			judged := strictDynamicJudged.Load() - beforeJudged
			// First (nCalls-16) calls hit the large-pool (>16) early-stop and
			// judge exactly 1 candidate each; the final 16 calls run the full
			// small-pool scan (16+15+...+1 = 136), for an exact total of 2120.
			const maxJudged = (nCalls - 16) + (16 * 17 / 2)
			if judged > maxJudged {
				t.Fatalf("%s judged %d candidates across %d calls (want <= %d)", tc.name, judged, nCalls, maxJudged)
			}
			if elapsed > 60*time.Second {
				t.Fatalf("%s took %v for %d writes (want < 60s)", tc.name, elapsed, nCalls)
			}
		})
	}
}

// TestStrictHTTP_JavaDateArrayServedAndPlainIntArrayRefused verifies that
// Jackson-serialized Java LocalDate/LocalDateTime arrays (including omitted
// trailing :00 seconds) are judged via dynamicval and served, while plain
// business integer arrays stay refused.
func TestStrictHTTP_JavaDateArrayServedAndPlainIntArrayRefused(t *testing.T) {
	now := time.Now().UTC()
	recAt := now.Add(-2 * time.Hour)
	parsedURL, _ := url.Parse("http://api.local/v1/events")
	makeMock := func(name, body string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HttpClient", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(nethttp.MethodPost),
					ProtoMajor: 1, ProtoMinor: 1,
					URL: "http://api.local/v1/events",
					Header: map[string]string{
						"Host":           "api.local",
						"Content-Type":   "application/json",
						"Content-Length": strconv.Itoa(len(body)),
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1,
					Header: map[string]string{"Content-Type": "application/json", "Content-Length": "11"},
					Body:   `{"ok":true}`,
				},
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		m.DeriveLifetime()
		return m
	}

	recDate := fmt.Sprintf("[%d,%d,%d]", recAt.Year(), int(recAt.Month()), recAt.Day())
	liveDate := fmt.Sprintf("[%d,%d,%d]", now.Year(), int(now.Month()), now.Day())
	recDT5 := fmt.Sprintf("[%d,%d,%d,%d,%d]", recAt.Year(), int(recAt.Month()), recAt.Day(), recAt.Hour(), recAt.Minute())
	liveDT6 := fmt.Sprintf("[%d,%d,%d,%d,%d,%d]", now.Year(), int(now.Month()), now.Day(), now.Hour(), now.Minute(), 37)

	cases := []struct {
		name      string
		recBody   string
		liveBody  string
		wantServe bool
	}{
		{name: "java_localdate_array", recBody: `{"eventDate":` + recDate + `,"kind":"sync"}`, liveBody: `{"eventDate":` + liveDate + `,"kind":"sync"}`, wantServe: true},
		{name: "java_localdatetime_5_vs_6_elements", recBody: `{"createdAt":` + recDT5 + `,"kind":"sync"}`, liveBody: `{"createdAt":` + liveDT6 + `,"kind":"sync"}`, wantServe: true},
		{name: "plain_business_int_array_refused", recBody: `{"scores":[100,200,300],"kind":"sync"}`, liveBody: `{"scores":[100,200,999],"kind":"sync"}`, wantServe: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := New(zap.NewNop()).(*HTTP)
			db := &shrinkingWritesDb{
				mockMemDb: &mockMemDb{mocks: []*models.Mock{makeMock("ev-1", tc.recBody)}, updateUnFilteredReturn: true},
				gen:       1,
			}
			in := &req{
				method: nethttp.MethodPost,
				url:    parsedURL,
				header: nethttp.Header{
					"Host":           {"api.local"},
					"Content-Type":   {"application/json"},
					"Content-Length": {strconv.Itoa(len(tc.liveBody))},
				},
				body: []byte(tc.liveBody),
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			gotServe := ok && stub != nil
			if gotServe != tc.wantServe {
				t.Fatalf("%s: got served=%v, want %v", tc.name, gotServe, tc.wantServe)
			}
		})
	}
}
