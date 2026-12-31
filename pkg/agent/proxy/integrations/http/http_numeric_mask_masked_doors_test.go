package http

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type custNumMaskedTestDb struct {
	*custHostTestDb
	fakes *mocknoise.DeliveredFakes
}

func (d *custNumMaskedTestDb) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return d.fakes
}

func newCustNumDeliveredFakes(livePhone string) *mocknoise.DeliveredFakes {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral(livePhone)
	return df
}

func mkCustNumMaskedPostMock(name string, seq int, body, respBody string) *models.Mock {
	m := mkCustHostPostMock(name, seq, body, respBody, nil)
	m.Spec.Metadata[piiMetadataKey] = "v1:test"
	m.Spec.Metadata[piiFieldsMetadataKey] = "phone: request.body.phone"
	return m
}

func runCustNumMaskedMatch(t *testing.T, h *HTTP, db *custNumMaskedTestDb, body string) (*models.Mock, bool) {
	t.Helper()
	u, err := url.Parse("http://127.0.0.1:8097/sms")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	in := &req{
		method: "POST",
		url:    u,
		header: http.Header{
			"Host":         []string{"127.0.0.1:8097"},
			"Content-Type": []string{"application/json"},
		},
		body: []byte(body),
	}
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, false, false, true, true)
	if matchErr != nil {
		t.Fatalf("h.match(%s): %v", body, matchErr)
	}
	return served, ok
}

func TestHTTP_CustNum_MaskedPhoneNoMarksAndLastDoorRefused(t *testing.T) {
	const (
		recPhone  = "+919202260201"
		livePhone = "+919202260202"
	)

	for _, tc := range []struct {
		name  string
		custA string
		custB string
		custC string
	}{
		{name: "plain_cust_a_b_c", custA: "cust-a", custB: "cust-b", custC: "cust-c"},
		{name: "digits_cust_24567_88888_66666", custA: "cust-24567", custB: "cust-88888", custC: "cust-66666"},
		{name: "bare_5digit_24567_24568_24569", custA: "24567", custB: "24568", custC: "24569"},
		{name: "date_running_cust_20261230_00017_18_19", custA: "cust-20261230-00017", custB: "cust-20261230-00018", custC: "cust-20261230-00019"},
	} {
		t.Run("masked_phone_no_marks_"+tc.name, func(t *testing.T) {
			h := &HTTP{Logger: zap.NewNop()}
			mA1 := mkCustNumMaskedPostMock("cn-a1", 1, `{"customer":"`+tc.custA+`","phone":"`+recPhone+`"}`, `{"receipt":9101}`)
			mA2 := mkCustNumMaskedPostMock("cn-a2", 2, `{"customer":"`+tc.custA+`","phone":"`+recPhone+`"}`, `{"receipt":9102}`)
			mB1 := mkCustNumMaskedPostMock("cn-b1", 3, `{"customer":"`+tc.custB+`","phone":"`+recPhone+`"}`, `{"receipt":9103}`)
			db := &custNumMaskedTestDb{
				custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
				fakes:          newCustNumDeliveredFakes(livePhone),
			}

			// Test 13: stranger C with masked phone and NO learned marks MUST be refused and use up nothing.
			if sC, okC := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custC+`","phone":"`+livePhone+`"}`); okC || sC != nil {
				t.Fatalf("custnum %s stranger %s: got (%v, %v), want refused", tc.name, tc.custC, okC, sC)
			}
			if len(db.used) != 0 {
				t.Fatalf("custnum %s refused stranger must use up nothing, used=%v", tc.name, db.used)
			}

			// Own calls A1, A2, B1 with live masked phone MUST still be answered in order.
			s1, ok1 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custA+`","phone":"`+livePhone+`"}`)
			if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":9101}` {
				t.Fatalf("custnum %s A1: got (%v, %v), want 9101", tc.name, ok1, s1)
			}
			s2, ok2 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custA+`","phone":"`+livePhone+`"}`)
			if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":9102}` {
				t.Fatalf("custnum %s A2: got (%v, %v), want 9102", tc.name, ok2, s2)
			}
			s3, ok3 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custB+`","phone":"`+livePhone+`"}`)
			if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":9103}` {
				t.Fatalf("custnum %s B1: got (%v, %v), want 9103", tc.name, ok3, s3)
			}
		})
	}

	t.Run("strictLastDoorServe_direct_refuses_custnum_when_judged_nil", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustNumMaskedPostMock("ld-a1", 1, `{"customer":"cust-24567","phone":"`+recPhone+`"}`, `{"receipt":9201}`)
		mA2 := mkCustNumMaskedPostMock("ld-a2", 2, `{"customer":"cust-24567","phone":"`+recPhone+`"}`, `{"receipt":9202}`)
		mB1 := mkCustNumMaskedPostMock("ld-b1", 3, `{"customer":"cust-88888","phone":"`+recPhone+`"}`, `{"receipt":9203}`)
		pool := []*models.Mock{mA1, mA2, mB1}
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier(pool),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}
		u, err := url.Parse("http://127.0.0.1:8097/sms")
		if err != nil {
			t.Fatalf("parse url: %v", err)
		}
		in := &req{
			method: "POST",
			url:    u,
			header: http.Header{
				"Host":         []string{"127.0.0.1:8097"},
				"Content-Type": []string{"application/json"},
			},
			body: []byte(`{"customer":"cust-66666","phone":"` + livePhone + `"}`),
		}
		ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
		ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
		ctx = context.WithValue(ctx, storeKey{}, db)
		live := destination{host: "127.0.0.1:8097"}
		served, retry, ldErr := h.strictLastDoorServe(ctx, in, live, pool, ownFn, db, strictNoise{}, true, nil, nil)
		if ldErr != nil {
			t.Fatalf("strictLastDoorServe err: %v", ldErr)
		}
		if retry || served != nil {
			t.Fatalf("strictLastDoorServe direct stranger cust-66666: got (served=%v, retry=%v), want (nil, false)", served, retry)
		}
		if len(db.used) != 0 {
			t.Fatalf("strictLastDoorServe refused stranger must use up nothing, used=%v", db.used)
		}
	})

	t.Run("json_array_body_items_customer_masked_phone_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustNumMaskedPostMock("arr-a1", 1, `{"items":[{"customer":"cust-24567"}],"phone":"`+recPhone+`"}`, `{"receipt":9251}`)
		mA2 := mkCustNumMaskedPostMock("arr-a2", 2, `{"items":[{"customer":"cust-24567"}],"phone":"`+recPhone+`"}`, `{"receipt":9252}`)
		mB1 := mkCustNumMaskedPostMock("arr-b1", 3, `{"items":[{"customer":"cust-88888"}],"phone":"`+recPhone+`"}`, `{"receipt":9253}`)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}
		if sC, okC := runCustNumMaskedMatch(t, h, db, `{"items":[{"customer":"cust-66666"}],"phone":"`+livePhone+`"}`); okC || sC != nil {
			t.Fatalf("json array stranger cust-66666: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("json array refused stranger must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runCustNumMaskedMatch(t, h, db, `{"items":[{"customer":"cust-24567"}],"phone":"`+livePhone+`"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":9251}` {
			t.Fatalf("json array own A1: got (%v, %v), want 9251", ok1, s1)
		}
	})

	t.Run("url_path_segment_customer_masked_phone_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mkPathMock := func(name string, seq int, cust, resp string) *models.Mock {
			m := mkCustNumMaskedPostMock(name, seq, `{"phone":"`+recPhone+`"}`, resp)
			m.Spec.HTTPReq.URL = "http://127.0.0.1:8097/customers/" + cust + "/orders"
			return m
		}
		mA1 := mkPathMock("path-a1", 1, "cust-24567", `{"receipt":9261}`)
		mA2 := mkPathMock("path-a2", 2, "cust-24567", `{"receipt":9262}`)
		mB1 := mkPathMock("path-b1", 3, "cust-88888", `{"receipt":9263}`)
		db := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}
		runPathMatch := func(cust string) (*models.Mock, bool) {
			u, err := url.Parse("http://127.0.0.1:8097/customers/" + cust + "/orders")
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			in := &req{
				method: "POST",
				url:    u,
				header: http.Header{
					"Host":         []string{"127.0.0.1:8097"},
					"Content-Type": []string{"application/json"},
				},
				body: []byte(`{"phone":"` + livePhone + `"}`),
			}
			ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
			ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
			ctx = context.WithValue(ctx, storeKey{}, db)
			var how servedAs
			ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, false, false, true, true)
			if matchErr != nil {
				t.Fatalf("h.match(%s): %v", cust, matchErr)
			}
			return served, ok
		}
		if sC, okC := runPathMatch("cust-66666"); okC || sC != nil {
			t.Fatalf("url path stranger cust-66666: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("url path refused stranger must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runPathMatch("cust-24567")
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":9261}` {
			t.Fatalf("url path own A1: got (%v, %v), want 9261", ok1, s1)
		}
	})

	t.Run("ord_date_running_number_masked_phone_same_and_next_day_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mSame1 := mkCustNumMaskedPostMock("ordm-s1", 1, `{"order_no":"ORD-20261230-4821","phone":"`+recPhone+`"}`, `{"receipt":9301}`)
		mSame2 := mkCustNumMaskedPostMock("ordm-s2", 2, `{"order_no":"ORD-20261230-4822","phone":"`+recPhone+`"}`, `{"receipt":9302}`)
		mSame3 := mkCustNumMaskedPostMock("ordm-s3", 3, `{"order_no":"ORD-20261230-4823","phone":"`+recPhone+`"}`, `{"receipt":9303}`)
		dbSame := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDb([]*models.Mock{mSame1, mSame2, mSame3}, nil),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}
		if s, ok := runCustNumMaskedMatch(t, h, dbSame, `{"order_no":"ORD-20261230-7302","phone":"`+livePhone+`"}`); !ok || s == nil {
			t.Fatalf("masked same-day ORD-20261230-7302: got (%v, %v), want answered", ok, s)
		}

		mNext1 := mkCustNumMaskedPostMock("ordm-n1", 1, `{"order_no":"ORD-20261220-4821","phone":"`+recPhone+`"}`, `{"receipt":9311}`)
		mNext2 := mkCustNumMaskedPostMock("ordm-n2", 2, `{"order_no":"ORD-20261220-4822","phone":"`+recPhone+`"}`, `{"receipt":9312}`)
		mNext3 := mkCustNumMaskedPostMock("ordm-n3", 3, `{"order_no":"ORD-20261220-4823","phone":"`+recPhone+`"}`, `{"receipt":9313}`)
		dbNext := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDb([]*models.Mock{mNext1, mNext2, mNext3}, nil),
			fakes:          newCustNumDeliveredFakes(livePhone),
		}
		if s, ok := runCustNumMaskedMatch(t, h, dbNext, `{"order_no":"ORD-20261230-7302","phone":"`+livePhone+`"}`); !ok || s == nil {
			t.Fatalf("masked next-day ORD-20261230-7302: got (%v, %v), want answered", ok, s)
		}
	})

	// Test 13 (custpod1-): learned marks on customer (and optionally phone)
	// combined with PII-masked phone (masked in recording, real in live call).
	// Stranger C asking first MUST be refused via shared Rule 5 even when
	// dynamic evaluation hits s.marks.allowsDiff, leaving A1, A2, B1 intact.
	for _, markMode := range []struct {
		name  string
		noise map[string][]string
	}{
		{name: "mark_customer", noise: map[string][]string{"body.customer": nil}},
		{name: "mark_customer_and_phone", noise: map[string][]string{"body.customer": nil, "body.phone": nil}},
	} {
		for _, tc := range []struct {
			name  string
			custA string
			custB string
			custC string
		}{
			{name: "digits_24567_88888_66666", custA: "cust-24567", custB: "cust-88888", custC: "cust-66666"},
			{name: "pod_xk4f7_zz2b9_m7r2d", custA: "cust-xk4f7", custB: "cust-zz2b9", custC: "cust-m7r2d"},
			{name: "plain_a_b_c", custA: "cust-a", custB: "cust-b", custC: "cust-c"},
		} {
			t.Run("custpod1_test13_"+markMode.name+"_"+tc.name, func(t *testing.T) {
				h := &HTTP{Logger: zap.NewNop()}
				mA1 := mkCustNumMaskedPostMock("cp1m-a1", 1, `{"customer":"`+tc.custA+`","phone":"`+recPhone+`"}`, `{"receipt":9401}`)
				mA2 := mkCustNumMaskedPostMock("cp1m-a2", 2, `{"customer":"`+tc.custA+`","phone":"`+recPhone+`"}`, `{"receipt":9402}`)
				mB1 := mkCustNumMaskedPostMock("cp1m-b1", 3, `{"customer":"`+tc.custB+`","phone":"`+recPhone+`"}`, `{"receipt":9403}`)
				mA1.Spec.ReqBodyNoise = markMode.noise
				mA2.Spec.ReqBodyNoise = markMode.noise
				mB1.Spec.ReqBodyNoise = markMode.noise
				db := &custNumMaskedTestDb{
					custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1}),
					fakes:          newCustNumDeliveredFakes(livePhone),
				}

				// Stranger C asks first -> MUST be refused and consume nothing.
				if sC, okC := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custC+`","phone":"`+livePhone+`"}`); okC || sC != nil {
					t.Fatalf("custpod1 %s/%s stranger %s: got (%v, %v), want refused", markMode.name, tc.name, tc.custC, okC, sC)
				}
				if len(db.used) != 0 {
					t.Fatalf("custpod1 %s/%s refused stranger must use up nothing, used=%v", markMode.name, tc.name, db.used)
				}

				// Own calls A1, A2, B1 -> MUST be answered in order.
				s1, ok1 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custA+`","phone":"`+livePhone+`"}`)
				if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":9401}` {
					t.Fatalf("custpod1 %s/%s A1: got (%v, %v), want 9401", markMode.name, tc.name, ok1, s1)
				}
				s2, ok2 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custA+`","phone":"`+livePhone+`"}`)
				if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":9402}` {
					t.Fatalf("custpod1 %s/%s A2: got (%v, %v), want 9402", markMode.name, tc.name, ok2, s2)
				}
				s3, ok3 := runCustNumMaskedMatch(t, h, db, `{"customer":"`+tc.custB+`","phone":"`+livePhone+`"}`)
				if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":9403}` {
					t.Fatalf("custpod1 %s/%s B1: got (%v, %v), want 9403", markMode.name, tc.name, ok3, s3)
				}
			})
		}
	}

	// Rule 3: a masked place (PII-only metadata with m.Noise==nil OR secret-only
	// m.Noise with no PII metadata) that ALSO carries ReqBodyNoise and has NO
	// DeliveredPIIMaskedFakes must NEVER be refused by Rule 5 in learnedMarkAllowsDiff
	// (recording holds masked value; live call holds real value).
	t.Run("rule3_masked_pii_only_and_secret_only_with_learned_mark_never_refused", func(t *testing.T) {
		// 1) PII-only (keployPII + keployPIIFields, m.Noise==nil, DeliveredPIIMaskedFakes==nil):
		// recording has masked email, live call has real email, with ReqBodyNoise on body.email.
		hPII := &HTTP{Logger: zap.NewNop()}
		piiNoise := map[string][]string{"body.email": nil}
		mkPIIEmail := func(name string, seq int, maskedEmail, resp string) *models.Mock {
			m := mkCustHostPostMock(name, seq, `{"email":"`+maskedEmail+`","op":"notify"}`, resp, piiNoise)
			m.Spec.Metadata[piiMetadataKey] = "v1:test"
			m.Spec.Metadata[piiFieldsMetadataKey] = "email: request.body.email"
			return m
		}
		pA1 := mkPIIEmail("r3p-a1", 1, "masked-a@example.invalid", `{"receipt":9501}`)
		pA2 := mkPIIEmail("r3p-a2", 2, "masked-a@example.invalid", `{"receipt":9502}`)
		pB1 := mkPIIEmail("r3p-b1", 3, "masked-b@example.invalid", `{"receipt":9503}`)
		dbPII := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{pA1, pA2, pB1}),
			fakes:          nil,
		}
		if s, ok := runCustNumMaskedMatch(t, hPII, dbPII, `{"email":"real-alice@company.com","op":"notify"}`); !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":9501}` {
			t.Fatalf("rule3 PII-only masked+ReqBodyNoise: got (%v, %v), want 9501", ok, s)
		}

		// 2) Secret-only (m.Noise regex, no PII metadata, DeliveredPIIMaskedFakes==nil):
		// recording has masked secret value matching m.Noise, live call has real value.
		hSec := &HTTP{Logger: zap.NewNop()}
		secNoise := map[string][]string{"body.token": nil}
		mkSecMock := func(name string, seq int, maskedTok, resp string) *models.Mock {
			m := mkCustHostPostMock(name, seq, `{"token":"`+maskedTok+`","op":"auth"}`, resp, secNoise)
			m.Noise = []string{"^" + maskedTok + "$"}
			return m
		}
		sA1 := mkSecMock("r3s-a1", 1, "MASKED_SECRET_A_0001", `{"receipt":9511}`)
		sA2 := mkSecMock("r3s-a2", 2, "MASKED_SECRET_A_0001", `{"receipt":9512}`)
		sB1 := mkSecMock("r3s-b1", 3, "MASKED_SECRET_B_0002", `{"receipt":9513}`)
		dbSec := &custNumMaskedTestDb{
			custHostTestDb: newCustHostTestDbWithEarlier([]*models.Mock{sA1, sA2, sB1}),
			fakes:          nil,
		}
		if s, ok := runCustNumMaskedMatch(t, hSec, dbSec, `{"token":"real_live_secret_9999","op":"auth"}`); !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":9511}` {
			t.Fatalf("rule3 secret-only m.Noise+ReqBodyNoise: got (%v, %v), want 9511", ok, s)
		}
	})
}
