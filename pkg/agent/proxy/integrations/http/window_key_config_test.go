package http_test

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPWindow_ConfigMocksKeyedWhilePassthroughAndOptionsPinned(t *testing.T) {
	ts := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	regularConfig := &models.Mock{
		Kind: models.HTTP,
		Name: "cfg-get",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: ts,
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc:8080/api/items/42"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	keys, pinned, _ := integrations.ExtractWindowKeys(regularConfig)
	if pinned || len(keys) == 0 {
		t.Fatalf("regular type:config HTTP mock should be key-indexed and evictable, got keys=%v pinned=%v", keys, pinned)
	}

	ptMock := &models.Mock{
		Kind: models.HTTP,
		Name: "pt-record-one",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config", "passthrough": string(models.PassThroughRecordOne)},
			ReqTimestampMock: ts,
			HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://telemetry:8080/v1/traces"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	if _, ptPinned, _ := integrations.ExtractWindowKeys(ptMock); !ptPinned {
		t.Fatalf("recordOne passthrough mock must stay pinned")
	}

	optMock := &models.Mock{
		Kind: models.HTTP,
		Name: "cors-preflight",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: ts,
			HTTPReq:          &models.HTTPReq{Method: models.Method("OPTIONS"), URL: "http://svc:8080/api/items"},
			HTTPResp:         &models.HTTPResp{StatusCode: 204},
		},
	}
	if _, optPinned, _ := integrations.ExtractWindowKeys(optMock); !optPinned {
		t.Fatalf("OPTIONS CORS preflight mock must stay pinned")
	}

	if !integrations.WindowKindStreaming(models.HTTP) {
		t.Fatalf("models.HTTP must register transient window streaming support")
	}
}
