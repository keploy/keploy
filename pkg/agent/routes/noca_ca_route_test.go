package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestCACertRouteSignalsNoCAModeAndFailsClosedOtherwise(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	ag := &Agent{logger: zap.NewNop()}

	// When no-CA mode is active, GET /ca returns 204 + X-Keploy-No-CA: 1.
	pTls.SetNoCAMode(true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ca", nil)
	ag.CACert(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("GET /ca in no-CA mode = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get(models.AgentNoCAHeader); got != "1" {
		t.Fatalf("GET /ca header %s = %q, want 1", models.AgentNoCAHeader, got)
	}

	// When no-CA mode is off and no active CA exists, GET /ca must NOT return 204.
	pTls.SetNoCAMode(false)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/ca", nil)
	ag.CACert(rec2, req2)
	if rec2.Header().Get(models.AgentNoCAHeader) != "" {
		t.Fatalf("unexpected %s header when no-CA mode is off", models.AgentNoCAHeader)
	}
	if len(pTls.ActiveCACertPEM()) == 0 && rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /ca with no active CA and no-CA off = %d, want 503", rec2.Code)
	}
}

func TestCACertRouteSignalsSkipJavaTrustStoreHeader(t *testing.T) {
	pTls.ResetCAReadyForTest()
	t.Cleanup(pTls.ResetCAReadyForTest)

	ag := &Agent{logger: zap.NewNop()}
	fakePEM := []byte("-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n")

	pTls.SetSkipJavaTrustStore(true)
	rec := httptest.NewRecorder()
	ag.writeCACert(rec, fakePEM)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ca with SkipJavaTrustStore=true = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get(models.AgentSkipJavaTrustStoreHeader); got != "1" {
		t.Fatalf("header %s = %q, want 1", models.AgentSkipJavaTrustStoreHeader, got)
	}

	pTls.SetSkipJavaTrustStore(false)
	rec2 := httptest.NewRecorder()
	ag.writeCACert(rec2, fakePEM)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /ca with SkipJavaTrustStore=false = %d, want 200", rec2.Code)
	}
	if got := rec2.Header().Get(models.AgentSkipJavaTrustStoreHeader); got != "" {
		t.Fatalf("unexpected header %s = %q when SkipJavaTrustStore=false", models.AgentSkipJavaTrustStoreHeader, got)
	}
}
