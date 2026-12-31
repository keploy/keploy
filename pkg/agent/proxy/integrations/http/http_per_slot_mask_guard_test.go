package http_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_PerSlotMaskGuard_UnmaskedReferenceIDRefused verifies that masking
// one field (such as password_hash or email) via Mock.Noise does not switch off
// guards or quick indexes for unmasked sibling reference IDs on scalar reads,
// bare-receipt writes, array-body lookups, or URL path/query calls, while still
// allowing app-minted distinct UUID writes and matching recorded callers whose
// masked field value differs at replay time.
func TestHTTP_PerSlotMaskGuard_UnmaskedReferenceIDRefused(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		numPauses = 5
		perPause  = 60 // 300 outside recordings (>256)
	)
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration((p-1)*60+45)*time.Second + time.Duration(j)*2*time.Millisecond)
	}
	stampMasked := func(m *models.Mock, maskedVal, fieldLabel string) {
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = make(map[string]string)
		}
		m.Spec.Metadata["keployPII"] = "v1:hash"
		m.Spec.Metadata["keployPIIFields"] = fieldLabel
		m.Spec.Metadata["keployPIINoise"] = "1"
		m.Noise = []string{"^" + regexp.QuoteMeta(maskedVal) + "$"}
	}

	t.Run("onewhash_bare_write_repeating_ref_uuid", func(t *testing.T) {
		const (
			recCustUUID = "11111111-1111-4111-8111-000000000001"
			url         = "http://127.0.0.1:8097/api/v1/credentials"
		)
		buildOutside := func() []*models.Mock {
			out := make([]*models.Mock, 0, numPauses*perPause)
			seq := 0
			for p := 1; p <= numPauses; p++ {
				for j := 0; j < perPause; j++ {
					seq++
					maskedHash := fmt.Sprintf("hash_masked_%06d_abcdef", seq)
					body := fmt.Sprintf(`{"customer_id":"%s","password_hash":"%s"}`, recCustUUID, maskedHash)
					m := makeR5ProdMock(
						fmt.Sprintf("onewhash-out-%d", seq),
						http.MethodPost, url, "application/json", body,
						`{"ok":true}`, pauseTS(p, j), false,
					)
					stampMasked(m, maskedHash, "request.body.password_hash")
					out = append(out, m)
				}
			}
			return out
		}

		for _, openTest := range []bool{false, true} {
			mode := "between"
			if openTest {
				mode = "open"
			}
			t.Run(mode, func(t *testing.T) {
				var own []*models.Mock
				if openTest {
					for i := 1; i <= 5; i++ {
						maskedHash := fmt.Sprintf("hash_own_%06d_abcdef", i)
						body := fmt.Sprintf(`{"customer_id":"%s","password_hash":"%s"}`, recCustUUID, maskedHash)
						m := makeR5ProdMock(
							fmt.Sprintf("onewhash-own-%d", i),
							http.MethodPost, url, "application/json", body,
							fmt.Sprintf(`{"ok":true,"own":%d}`, i),
							base.Add(2*60*time.Second+25*time.Second+time.Duration(i)*time.Millisecond), true,
						)
						stampMasked(m, maskedHash, "request.body.password_hash")
						own = append(own, m)
					}
				}
				db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, buildOutside(), own, 3, openTest)
				h := httpparser.New(zap.NewNop())
				httpparser.ResetHTTPShapeBucketCounters()

				// 200 concurrent callers with never-recorded customer_id UUIDs
				// must ALL be refused (between) or claim at most the 5 own rows
				// with zero leaks from the 300 outside recordings.
				var refused, okOwn, leaked atomic.Int64
				var wg sync.WaitGroup
				for c := 1; c <= 200; c++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						stranger := fmt.Sprintf("99999999-9999-4999-8999-%012x", id)
						liveBody := fmt.Sprintf(`{"customer_id":"%s","password_hash":"live_hash_%06d"}`, stranger, id)
						code, _, rb := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveBody)
						if code == http.StatusBadGateway {
							refused.Add(1)
						} else if openTest && code == http.StatusOK && rb != `{"ok":true}` {
							okOwn.Add(1)
						} else {
							leaked.Add(1)
						}
					}(c)
				}
				wg.Wait()
				if leaked.Load() != 0 {
					t.Fatalf("[%s] onewhash stranger customer_id leaked outside bare-receipt write: leaked=%d refused=%d okOwn=%d",
						mode, leaked.Load(), refused.Load(), okOwn.Load())
				}
				if !openTest && refused.Load() != 200 {
					t.Fatalf("[%s] expected 200 refused, got refused=%d", mode, refused.Load())
				}
				if !openTest && httpparser.HTTPShapeBucketSlowPathCount() != 0 {
					t.Errorf("[%s] expected O(1) quick refusal with slowPath=0, got %d", mode, httpparser.HTTPShapeBucketSlowPathCount())
				}

				// Recorded customer_id with a different live password_hash must still match.
				hitBody := fmt.Sprintf(`{"customer_id":"%s","password_hash":"live_hash_recorded_caller"}`, recCustUUID)
				code, _, _ := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", hitBody)
				if code != http.StatusOK {
					t.Fatalf("[%s] recorded customer_id with different masked password_hash must match, got %d", mode, code)
				}
			})
		}
	})

	t.Run("newwhash_bare_write_distinct_app_uuid", func(t *testing.T) {
		const url = "http://127.0.0.1:8097/api/v1/sessions"
		mkHighEntropyUUID := func(seed uint64) string {
			a := (seed*0x9e3779b97f4a7c15 ^ 0x4f1bbcdcbfa54001)
			b := (seed*0xbf58476d1ce4e5b9 ^ 0x94d049bb133111eb)
			return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
				uint32(a>>32), uint16(a>>16), uint16(a&0x0fff), uint16((b>>48)&0x0fff), b&0xffffffffffff)
		}
		out := make([]*models.Mock, 0, numPauses*perPause)
		seq := 0
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq++
				appUUID := mkHighEntropyUUID(uint64(seq))
				maskedHash := fmt.Sprintf("sess_masked_%06d_xyz", seq)
				body := fmt.Sprintf(`{"id":"%s","password_hash":"%s"}`, appUUID, maskedHash)
				m := makeR5ProdMock(
					fmt.Sprintf("newwhash-out-%d", seq),
					http.MethodPost, url, "application/json", body,
					`{"ok":true}`, pauseTS(p, j), false,
				)
				stampMasked(m, maskedHash, "request.body.password_hash")
				out = append(out, m)
			}
		}
		db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, out, nil, 3, false)
		h := httpparser.New(zap.NewNop())

		// New app-minted UUID alongside masked password_hash must confirm.
		liveBody := fmt.Sprintf(`{"id":"%s","password_hash":"live_sess_hash_999"}`, mkHighEntropyUUID(999999))
		code, _, _ := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveBody)
		if code != http.StatusOK {
			t.Fatalf("newwhash bare write with distinct recorded UUIDs must confirm new app-minted UUID, got %d", code)
		}
	})

	t.Run("one3kmail_scalar_read_repeating_ref_uuid", func(t *testing.T) {
		const (
			recCustUUID = "33333333-3333-4333-8333-000000000001"
			url         = "http://127.0.0.1:8097/api/v1/account-lookup"
		)
		out := make([]*models.Mock, 0, numPauses*perPause)
		seq := 0
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq++
				maskedEmail := fmt.Sprintf("user_%06d@masked.example", seq)
				body := fmt.Sprintf(`{"customer_id":"%s","email":"%s"}`, recCustUUID, maskedEmail)
				m := makeR5ProdMock(
					fmt.Sprintf("one3kmail-out-%d", seq),
					http.MethodPost, url, "application/json", body,
					fmt.Sprintf(`{"customer_id":"%s","tier":"gold"}`, recCustUUID),
					pauseTS(p, j), false,
				)
				stampMasked(m, maskedEmail, "request.body.email")
				out = append(out, m)
			}
		}
		db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, out, nil, 3, false)
		h := httpparser.New(zap.NewNop())
		httpparser.ResetHTTPShapeBucketCounters()

		// Stranger customer_id must be refused in O(1) without slow path.
		missBody := `{"customer_id":"77777777-7777-4777-8777-000000000001","email":"stranger@live.example"}`
		code, _, _ := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", missBody)
		if code != http.StatusBadGateway {
			t.Fatalf("one3kmail stranger customer_id must refuse (502), got %d", code)
		}
		if httpparser.HTTPShapeBucketSlowPathCount() != 0 {
			t.Errorf("one3kmail stranger expected slowPath=0, got %d", httpparser.HTTPShapeBucketSlowPathCount())
		}

		// Recorded customer_id with different live email must match.
		hitBody := fmt.Sprintf(`{"customer_id":"%s","email":"real_live_user@live.example"}`, recCustUUID)
		code, _, rb := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", hitBody)
		if code != http.StatusOK || rb == "" {
			t.Fatalf("one3kmail recorded customer_id with different live email must match, got %d body=%q", code, rb)
		}
	})

	t.Run("array_read_masked_other_field_unmasked_ref_id", func(t *testing.T) {
		const (
			recCustUUID = "44444444-4444-4444-8444-000000000001"
			url         = "http://127.0.0.1:8097/api/v1/batch-lookup"
		)
		out := make([]*models.Mock, 0, numPauses*perPause)
		seq := 0
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq++
				maskedEmail := fmt.Sprintf("arr_%06d@masked.example", seq)
				itemUUID := fmt.Sprintf("55555555-5555-4555-8555-%012x", seq)
				body := fmt.Sprintf(`{"customer_id":"%s","email":"%s","ids":["%s"]}`, recCustUUID, maskedEmail, itemUUID)
				m := makeR5ProdMock(
					fmt.Sprintf("arrmail-out-%d", seq),
					http.MethodPost, url, "application/json", body,
					fmt.Sprintf(`{"items":[{"id":"%s"}]}`, itemUUID),
					pauseTS(p, j), false,
				)
				stampMasked(m, maskedEmail, "request.body.email")
				out = append(out, m)
			}
		}
		db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, out, nil, 3, false)
		h := httpparser.New(zap.NewNop())

		// Stranger customer_id with recorded item UUID must refuse.
		missBody := `{"customer_id":"66666666-6666-4666-8666-000000000001","email":"other@live.example","ids":["55555555-5555-4555-8555-000000000079"]}`
		code, _, _ := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", missBody)
		if code != http.StatusBadGateway {
			t.Fatalf("array read with stranger customer_id must refuse (502), got %d", code)
		}

		// Recorded customer_id + recorded item UUID + different live email must match.
		hitBody := fmt.Sprintf(`{"customer_id":"%s","email":"real@live.example","ids":["55555555-5555-4555-8555-000000000079"]}`, recCustUUID)
		code, _, _ = sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", hitBody)
		if code != http.StatusOK {
			t.Fatalf("array read with recorded customer_id and masked email diff must match, got %d", code)
		}
	})

	t.Run("url_path_unmasked_id_with_masked_query_email", func(t *testing.T) {
		const recCust = "cust-alpha-001"
		const maskedEmail = "masked_contact_991@masked.example"
		m := makeR5ProdMock(
			"url-masked-query-1",
			http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:8097/api/v1/customers/%s?email=%s", recCust, maskedEmail),
			"", "", fmt.Sprintf(`{"customer":"%s"}`, recCust),
			base.Add(45*time.Second), false,
		)
		stampMasked(m, maskedEmail, "request.query.email")

		db, _ := buildAuditCountedEnv(t, base, liveNow, 2, []*models.Mock{m}, nil, 1, false)
		h := httpparser.New(zap.NewNop())

		// Unmasked customer path segment differs while query email matches:
		// must NOT spend piiMaskSlotsLeft or bypass outsideReadFitsCandidate.
		code, _, _ := sendR5HTTP(t, h, db, http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:8097/api/v1/customers/cust-stranger-999?email=%s", maskedEmail), "", "")
		if code != http.StatusBadGateway {
			t.Fatalf("unmasked customer path segment diff must refuse (502), got %d", code)
		}

		// Recorded customer path segment with different live email must match.
		code, _, _ = sendR5HTTP(t, h, db, http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:8097/api/v1/customers/%s?email=real_live@live.example", recCust), "", "")
		if code != http.StatusOK {
			t.Fatalf("recorded customer path segment with masked query email diff must match, got %d", code)
		}
	})

	t.Run("legacy_in_doubt_200c_shared_pass", func(t *testing.T) {
		// Legacy recordings carrying keployPIIFields without Mock.Noise stay
		// "in doubt" (Undecided) and MUST still be refused for 200 concurrent
		// never-recorded callers in ONE shared pass (zero slow-path blowup).
		const (
			recCustUUID = "a4a4a4a4-4444-4444-8444-000000000001"
			url         = "http://127.0.0.1:8097/api/v1/legacy-lookup"
		)
		out := make([]*models.Mock, 0, numPauses*perPause)
		seq := 0
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq++
				body := fmt.Sprintf(`{"customer_id":"%s","email":"legacy_%06d@masked.example"}`, recCustUUID, seq)
				m := makeR5ProdMock(
					fmt.Sprintf("legacy-indoubt-%d", seq),
					http.MethodPost, url, "application/json", body,
					fmt.Sprintf(`{"customer_id":"%s","seq":%d}`, recCustUUID, seq),
					pauseTS(p, j), false,
				)
				m.Spec.Metadata["keployPII"] = "v1"
				m.Spec.Metadata["keployPIIFields"] = "request.body.email"
				out = append(out, m)
			}
		}
		db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, out, nil, 3, false)
		h := httpparser.New(zap.NewNop())
		httpparser.ResetHTTPShapeBucketCounters()

		var refused, leaked atomic.Int64
		var wg sync.WaitGroup
		start := time.Now()
		for c := 1; c <= 200; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				stranger := fmt.Sprintf("b5b5b5b5-5555-4555-8555-%012x", id)
				liveBody := fmt.Sprintf(`{"customer_id":"%s","email":"stranger_%d@live.example"}`, stranger, id)
				code, _, _ := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveBody)
				if code == http.StatusBadGateway {
					refused.Add(1)
				} else {
					leaked.Add(1)
				}
			}(c)
		}
		wg.Wait()
		elapsed := time.Since(start)
		t.Logf("[legacy_in_doubt_200c] refused=%d leaked=%d slowPath=%d elapsed=%s",
			refused.Load(), leaked.Load(), httpparser.HTTPShapeBucketSlowPathCount(), elapsed)
		if leaked.Load() != 0 || refused.Load() != 200 {
			t.Fatalf("legacy in-doubt 200c expected 200 refused / 0 leaked, got refused=%d leaked=%d",
				refused.Load(), leaked.Load())
		}
		if httpparser.HTTPShapeBucketSlowPathCount() != 0 {
			t.Errorf("legacy in-doubt 200c expected slowPath=0 (shared pass), got %d",
				httpparser.HTTPShapeBucketSlowPathCount())
		}
	})

	t.Run("one3kmail_and_custqlmail_array_route_per_place", func(t *testing.T) {
		const url = "http://127.0.0.1:8097/own/find"
		for _, mode := range []struct {
			name        string
			withNoise   bool
			withKey     bool
			answerOnly  bool
			piiFieldVal string
		}{
			{name: "one3kmail_with_key", withNoise: true, withKey: true, piiFieldVal: "email: request.body.email"},
			{name: "one3kmail_without_key", withNoise: true, withKey: false, piiFieldVal: "email: request.body.email"},
			{name: "one3kana_without_key", withNoise: true, withKey: false, answerOnly: true, piiFieldVal: "email: response.body.email"},
		} {
			mode := mode
			t.Run(mode.name, func(t *testing.T) {
				out := make([]*models.Mock, 0, numPauses*perPause)
				recCustsPause2 := make([]string, 0, 5)
				recCustsPause3 := make([]string, 0, 5)
				seq := 0
				for p := 1; p <= numPauses; p++ {
					for j := 0; j < perPause; j++ {
						seq++
						custUUID := fmt.Sprintf("679ca37c-dcf8-4c78-a3e0-%012x", seq)
						if p == 2 && len(recCustsPause2) < 5 {
							recCustsPause2 = append(recCustsPause2, custUUID)
						}
						if p == 3 && len(recCustsPause3) < 5 {
							recCustsPause3 = append(recCustsPause3, custUUID)
						}
						reqUUID := fmt.Sprintf("75a004fd-0236-4a9b-adb1-%012x", seq)
						fakeEmail := fmt.Sprintf("fake_%06d@masked.example", seq)
						reqBody := fmt.Sprintf(
							`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
							reqUUID, custUUID, fakeEmail,
						)
						respBody := fmt.Sprintf("own-%s", custUUID)
						if mode.answerOnly {
							reqBody = fmt.Sprintf(
								`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
								reqUUID, custUUID,
							)
							respBody = fmt.Sprintf(`{"value":"own-%s","email":"%s"}`, custUUID, fakeEmail)
						}
						m := makeR5ProdMock(
							fmt.Sprintf("arr-mail-%s-%d", mode.name, seq),
							http.MethodPost, url, "application/json", reqBody, respBody,
							pauseTS(p, j), false,
						)
						m.Spec.Metadata["keployPII"] = "v1"
						m.Spec.Metadata["keployPIIFields"] = mode.piiFieldVal
						if mode.withKey {
							m.Spec.Metadata["keployPIINoise"] = "1"
						}
						if mode.withNoise {
							m.Noise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
						}
						out = append(out, m)
					}
				}
				own := make([]*models.Mock, 0, 5)
				ownCusts := make([]string, 0, 5)
				for i := 1; i <= 5; i++ {
					custUUID := fmt.Sprintf("f68ec4f0-c6df-4013-a749-%012x", i)
					ownCusts = append(ownCusts, custUUID)
					reqUUID := fmt.Sprintf("994947c5-d9dd-4c32-a26d-%012x", i)
					fakeEmail := fmt.Sprintf("fake_own_%03d@masked.example", i)
					reqBody := fmt.Sprintf(
						`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
						reqUUID, custUUID, fakeEmail,
					)
					respBody := fmt.Sprintf("own-%s", custUUID)
					if mode.answerOnly {
						reqBody = fmt.Sprintf(
							`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
							reqUUID, custUUID,
						)
						respBody = fmt.Sprintf(`{"value":"own-%s","email":"%s"}`, custUUID, fakeEmail)
					}
					pm := makeR5ProdMock(
						fmt.Sprintf("arr-own-%s-%d", mode.name, i),
						http.MethodPost, url, "application/json", reqBody, respBody,
						base.Add(time.Duration(10+i)*time.Second), true,
					)
					pm.Spec.Metadata["keployPII"] = "v1"
					pm.Spec.Metadata["keployPIIFields"] = mode.piiFieldVal
					if mode.withKey {
						pm.Spec.Metadata["keployPIINoise"] = "1"
					}
					if mode.withNoise {
						pm.Noise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
					}
					own = append(own, pm)
				}

				for _, openState := range []bool{false, true} {
					stateName := "between"
					if openState {
						stateName = "open"
					}
					t.Run(stateName, func(t *testing.T) {
						db, _ := buildAuditCountedEnv(t, base, liveNow, numPauses, out, own, 3, openState)
						h := httpparser.New(zap.NewNop())
						httpparser.ResetHTTPShapeBucketCounters()

						// 1. Open test's own customer with real live email must return its own answer when open.
						if openState {
							ownCust := ownCusts[0]
							liveOwnBody := fmt.Sprintf(
								`{"request_id":"e3e3e3e3-3333-4333-8333-000000000001","customer":"%s","email":"real_own@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
								ownCust,
							)
							if mode.answerOnly {
								liveOwnBody = fmt.Sprintf(
									`{"request_id":"e3e3e3e3-3333-4333-8333-000000000001","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
									ownCust,
								)
							}
							code, _, body := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveOwnBody)
							if code != http.StatusOK || !strings.Contains(body, "own-"+ownCust) {
								t.Fatalf("%s/%s open test own customer expected 200 own-%s, got code=%d body=%q",
									mode.name, stateName, ownCust, code, body)
							}
						}

						// 2. Recorded outside customer from visible pause (pause 2 when tc-3 open, pause 3 when in gap 3)
						// with real live email must return its own answer in O(1).
						recCust := recCustsPause3[0]
						if openState {
							recCust = recCustsPause2[0]
						}
						liveRecBody := fmt.Sprintf(
							`{"request_id":"e2e2e2e2-2222-4222-8222-000000000001","customer":"%s","email":"real_cust@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
							recCust,
						)
						if mode.answerOnly {
							liveRecBody = fmt.Sprintf(
								`{"request_id":"e2e2e2e2-2222-4222-8222-000000000001","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
								recCust,
							)
						}
						code, _, body := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveRecBody)
						if code != http.StatusOK || !strings.Contains(body, "own-"+recCust) {
							t.Fatalf("%s/%s recorded outside customer expected 200 own-%s, got code=%d body=%q",
								mode.name, stateName, recCust, code, body)
						}

						// 3. Recorded customer with a clear sibling mismatch (status=closed) must refuse (502).
						badStatusBody := strings.ReplaceAll(liveRecBody, `"open"`, `"closed"`)
						code, _, _ = sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", badStatusBody)
						if code != http.StatusBadGateway {
							t.Fatalf("%s/%s clear sibling mismatch must refuse (502), got %d",
								mode.name, stateName, code)
						}

						// 4. 200 concurrent never-recorded callers must return 0 foreign rows and slowPath=0
						// (between: all 200 refused; open: at most the open test's remaining own recordings once each, rest refused).
						var refused, ownServed, foreignLeaked atomic.Int64
						var ownMu sync.Mutex
						ownSeen := make(map[string]int, 5)
						var wg sync.WaitGroup
						start := time.Now()
						for c := 1; c <= 200; c++ {
							wg.Add(1)
							go func(id int) {
								defer wg.Done()
								stranger := fmt.Sprintf("c9c9c9c9-9999-4999-8999-%012x", id)
								reqID := fmt.Sprintf("d1d1d1d1-1111-4111-8111-%012x", id)
								liveBody := fmt.Sprintf(
									`{"request_id":"%s","customer":"%s","email":"real_%d@shop-mail.com","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
									reqID, stranger, id,
								)
								if mode.answerOnly {
									liveBody = fmt.Sprintf(
										`{"request_id":"%s","customer":"%s","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
										reqID, stranger,
									)
								}
								code, _, body := sendR5HTTP(t, h, db, http.MethodPost, url, "application/json", liveBody)
								if code == http.StatusBadGateway {
									refused.Add(1)
								} else if openState && strings.Contains(body, "own-f68ec4f0-c6df-4013-a749-") {
									ownServed.Add(1)
									ownMu.Lock()
									ownSeen[body]++
									ownMu.Unlock()
								} else {
									foreignLeaked.Add(1)
								}
							}(c)
						}
						wg.Wait()
						elapsed := time.Since(start)
						t.Logf("[%s/%s] 200c never-recorded: refused=%d ownServed=%d foreign=%d slowPath=%d elapsed=%s",
							mode.name, stateName, refused.Load(), ownServed.Load(), foreignLeaked.Load(), httpparser.HTTPShapeBucketSlowPathCount(), elapsed)
						if foreignLeaked.Load() != 0 {
							t.Fatalf("%s/%s leaked %d foreign rows", mode.name, stateName, foreignLeaked.Load())
						}
						if !openState && refused.Load() != 200 {
							t.Fatalf("%s/%s expected 200 refused, got refused=%d ownServed=%d",
								mode.name, stateName, refused.Load(), ownServed.Load())
						}
						if openState {
							if ownServed.Load() > 4 || refused.Load()+ownServed.Load() != 200 {
								t.Fatalf("%s/%s expected <=4 remaining own rows and 0 foreign, got refused=%d ownServed=%d",
									mode.name, stateName, refused.Load(), ownServed.Load())
							}
							for k, cnt := range ownSeen {
								if cnt != 1 {
									t.Fatalf("%s/%s open own row %q served %d times (want 1)", mode.name, stateName, k, cnt)
								}
							}
						}
						if httpparser.HTTPShapeBucketSlowPathCount() != 0 {
							t.Errorf("%s/%s expected slowPath=0, got %d",
								mode.name, stateName, httpparser.HTTPShapeBucketSlowPathCount())
						}
					})
				}
			})
		}
	})
}
