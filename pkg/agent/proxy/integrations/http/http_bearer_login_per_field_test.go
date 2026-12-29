package http

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeBearerObfuscatedMock(name, method, rawURL, fakeToken, body string, concurrent bool) *models.Mock {
	return &models.Mock{
		Kind:  models.HTTP,
		Name:  name,
		Noise: []string{"^Bearer " + fakeToken + "$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "HTTP_CLIENT",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: map[string]string{
					"Authorization": "Bearer " + fakeToken,
					"Content-Type":  "application/json",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Concurrent: concurrent,
			Consume:    models.ConsumeReuse,
		},
	}
}

func TestHTTP_BearerRedactedLogin_ExemptAcrossHeaderWindowAndGiantChecks(t *testing.T) {
	const fakeTok = "ddx8Yn6yRz4JwB9aKd2NeAk8ZnAz9Zm5"
	const liveTok = "liveToken9876543210abcdef"

	m := makeBearerObfuscatedMock("bearer-rec-1", http.MethodGet, "http://127.0.0.1:8097/api/items/42", fakeTok, "", true)
	liveURL, err := url.Parse("http://127.0.0.1:8097/api/items/42")
	if err != nil {
		t.Fatal(err)
	}
	liveInput := &req{
		method: http.MethodGet,
		url:    liveURL,
		header: http.Header{
			"Authorization": {"Bearer " + liveTok},
			"Content-Type":  {"application/json"},
		},
	}

	if mockHasDifferingLoginHeader(liveInput, m, strictNoise{}) {
		t.Fatalf("mockHasDifferingLoginHeader returned true for Noise-redacted Bearer header")
	}

	// Unredacted differing Bearer token must still be flagged as differing.
	mUnredacted := makeBearerObfuscatedMock("bearer-unredacted", http.MethodGet, "http://127.0.0.1:8097/api/items/42", fakeTok, "", true)
	mUnredacted.Noise = nil
	if !mockHasDifferingLoginHeader(liveInput, mUnredacted, strictNoise{}) {
		t.Fatalf("mockHasDifferingLoginHeader returned false for unredacted differing Bearer header")
	}

	// Window metadata helpers must ignore Noise-redacted Authorization headers.
	if mockMayContributeToLoginWall(m) {
		t.Fatalf("mockMayContributeToLoginWall returned true for Noise-redacted Bearer header")
	}
	if mockHasOutsideLoginHeader(m) {
		t.Fatalf("mockHasOutsideLoginHeader returned true for Noise-redacted Bearer header")
	}
	acc := newHTTPWindowMetaAccumulator()
	acc.Add(m)
	m2 := makeBearerObfuscatedMock("bearer-rec-2", http.MethodGet, "http://127.0.0.1:8097/api/items/43", "zz99DifferentFakeToken1234567890", "", true)
	acc.Add(m2)
	meta, _ := acc.Result().(*httpGlobalPoolMeta)
	if meta == nil {
		t.Fatalf("expected non-nil httpGlobalPoolMeta")
	}
	if meta.hasLoginWall {
		t.Fatalf("httpWindowMetaAccumulator set hasLoginWall=true for Noise-redacted Bearer mocks")
	}
	for k, cm := range meta.cohorts {
		if len(cm.loginHashes) != 0 {
			t.Fatalf("cohort %q hashed %d redacted login headers (want 0)", k, len(cm.loginHashes))
		}
	}

	// Giant exact outside header check must accept live Bearer against Noise-redacted Bearer.
	liveLower := map[string]string{
		"authorization": "Bearer " + liveTok,
		"content-type":  "application/json",
	}
	if !sameOutsideLoginAndCredHeaders(liveLower, m) {
		t.Fatalf("sameOutsideLoginAndCredHeaders rejected Noise-redacted Bearer header")
	}
	if sameOutsideLoginAndCredHeaders(liveLower, mUnredacted) {
		t.Fatalf("sameOutsideLoginAndCredHeaders accepted unredacted differing Bearer header")
	}

	// Concurrent mock with Noise-redacted Bearer must survive filterLoginWallFits.
	h := &HTTP{Logger: zap.NewNop()}
	kept, _, _ := h.filterLoginWallFits(context.Background(), liveInput, liveDestination(context.Background(), liveInput), []*models.Mock{m}, nil, nil, strictNoise{})
	if len(kept) != 1 || kept[0] != m {
		t.Fatalf("filterLoginWallFits dropped Concurrent mock with Noise-redacted Bearer: got %d kept", len(kept))
	}

	// cachedMockPerson must not extract a fake Basic-auth person when Authorization is redacted.
	fakeBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("masked_user:masked_pass"))
	mBasic := &models.Mock{
		Kind:  models.HTTP,
		Name:  "basic-redacted",
		Noise: []string{"^" + fakeBasic + "$"},
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodGet),
				URL:    "http://127.0.0.1:8097/api/profile",
				Header: map[string]string{"Authorization": fakeBasic},
			},
		},
	}
	if got := h.cachedMockPerson(mBasic); got != "" {
		t.Fatalf("cachedMockPerson returned %q for Noise-redacted Basic Authorization (want empty)", got)
	}
}

func TestHTTP_PerSlotPIIURLProof_RejectsUnmaskedCustomerID(t *testing.T) {
	// Recording masks ONLY email query param (Noise matches fake email), while
	// customer_id is clear-text and must NEVER be excused by piiMaskSlotsLeft.
	m := &models.Mock{
		Kind:  models.HTTP,
		Name:  "query-email-masked",
		Noise: []string{`^masked\.user@example\.com$`},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "v1:test",
				"keployPIIFields": "email: request.query.email",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodGet),
				URL:    "http://127.0.0.1:8097/api/customers?customer_id=cust-1001&email=masked.user@example.com",
			},
		},
	}
	k := newStrictKnown(m, strictNoise{}, nil)
	st := &dynamicEvalState{mock: m}

	if !st.piiMaskedURLSlotProven(&k, "email", "masked.user@example.com") {
		t.Fatalf("expected masked email query value to be proven")
	}
	if st.piiMaskedURLSlotProven(&k, "customer_id", "cust-1001") {
		t.Fatalf("unmasked clear-text customer_id query value was wrongly proven as PII-masked")
	}

	// Legacy recording (empty Noise, keployPIIFields names only request.query.email)
	// must also reject clear-text customer_id.
	mLegacy := &models.Mock{
		Kind: models.HTTP,
		Name: "query-email-legacy",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "v1:legacy",
				"keployPIIFields": "email: request.query.email",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodGet),
				URL:    "http://127.0.0.1:8097/api/customers?customer_id=cust-1001&email=masked.user@example.com",
			},
		},
	}
	kLegacy := newStrictKnown(mLegacy, strictNoise{}, nil)
	stLegacy := &dynamicEvalState{mock: mLegacy}
	if !stLegacy.piiMaskedURLSlotProven(&kLegacy, "email", "masked.user@example.com") {
		t.Fatalf("expected legacy request.query.email to be proven")
	}
	if stLegacy.piiMaskedURLSlotProven(&kLegacy, "customer_id", "cust-1001") {
		t.Fatalf("legacy request.query.email wrongly proved clear-text customer_id")
	}
}
