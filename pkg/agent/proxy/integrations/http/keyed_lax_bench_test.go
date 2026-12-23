package http

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// BenchmarkKeyedLaxRead_SessionPool measures HTTP keyedLaxRead cost as the
// session/unfiltered pool grows across S in {0, 1k, 10k} mocks.
func BenchmarkKeyedLaxRead_SessionPool(b *testing.B) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	target := &models.Mock{
		Version: models.GetVersion(),
		Name:    "target-jwks",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://auth.internal/.well-known/jwks.json",
				Header: map[string]string{"Host": "auth.internal"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"keys":["k1"]}`},
		},
	}
	target.TestModeInfo.Lifetime = models.LifetimeSession
	target.TestModeInfo.LifetimeDerived = true
	target.TestModeInfo.IsSessionMapped = true
	target.TestModeInfo.IsFiltered = true

	parsedURL, err := url.Parse("http://auth.internal/.well-known/jwks.json")
	if err != nil {
		b.Fatal(err)
	}

	for _, sCount := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("S=%d", sCount), func(b *testing.B) {
			mocks := make([]*models.Mock, 0, sCount+1)
			for i := 0; i < sCount; i++ {
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("bg-%d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks"},
						ReqTimestampMock: base.Add(time.Duration(i+1) * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i+1)*time.Millisecond + time.Microsecond),
						HTTPReq: &models.HTTPReq{
							Method: models.Method("GET"),
							URL:    fmt.Sprintf("http://svc.internal/items/%d", i),
							Header: map[string]string{"Host": "svc.internal"},
						},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				mocks = append(mocks, m)
			}
			mocks = append(mocks, target)
			db := keyedDB(mocks...)
			h := &HTTP{Logger: zap.NewNop()}
			in := &req{
				method: "GET",
				url:    parsedURL,
				header: http.Header{"Host": {"auth.internal"}},
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rd, _, ok := h.keyedLaxRead(in, db, nil, nil)
				if !ok || len(rd.pass1) == 0 {
					b.Fatalf("expected keyedLaxRead hit, ok=%v pass1=%d", ok, len(rd.pass1))
				}
			}
		})
	}
}
