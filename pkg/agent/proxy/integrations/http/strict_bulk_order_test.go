package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestStrictHTTP_BulkWriteReorderedNDJSONAndNumberedForms(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	evalBodyCtx := func(t *testing.T, ctx context.Context, path, ct, recBody, liveBody string, mockReplay bool) (dynamicMatchCandidate, dynJudgeResult) {
		t.Helper()
		m := &models.Mock{
			Name: "bulk-rec",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(nethttp.MethodPost),
					URL:    "http://bulk.local" + path,
					Header: map[string]string{
						"Host":         "bulk.local",
						"Content-Type": ct,
					},
					Body: recBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: nethttp.StatusOK,
					Body:       `{"ok":true}`,
				},
				ReqTimestampMock: t0,
			},
		}
		in := sent(path, map[string]string{"Content-Type": ct}, liveBody)
		in.header.Set("Host", "bulk.local")
		live := destination{host: "bulk.local"}
		n := strictNoise{}
		diffs := strictDiff(t.Context(), in, live, m, n)
		if len(diffs) == 0 {
			t.Fatalf("expected non-empty strictDiff for %s", path)
		}
		opts := dynamicval.Options{
			RecordedAt: t0,
			Now:        t0.Add(24 * time.Hour),
			MockReplay: mockReplay,
		}
		return evalCandidateDynamicDiffsWithResult(ctx, in, path, "", nil, m, n, diffs, opts, dynamicBindingSnapshot{})
	}
	evalBody := func(t *testing.T, path, ct, recBody, liveBody string, mockReplay bool) (dynamicMatchCandidate, dynJudgeResult) {
		t.Helper()
		return evalBodyCtx(t, t.Context(), path, ct, recBody, liveBody, mockReplay)
	}

	for _, mode := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode)

			t.Run("ndjson_es_bulk_swapped_served_and_price_change_refused", func(t *testing.T) {
				rec := strings.Join([]string{
					`{"index":{"_index":"items","_id":"1"}}`,
					`{"name":"apple","price":120}`,
					`{"index":{"_index":"items","_id":"2"}}`,
					`{"name":"pear","price":80}`,
				}, "\n") + "\n"
				swapped := strings.Join([]string{
					`{"index":{"_index":"items","_id":"2"}}`,
					`{"name":"pear","price":80}`,
					`{"index":{"_index":"items","_id":"1"}}`,
					`{"name":"apple","price":120}`,
				}, "\n") + "\n"
				priceChanged := strings.Join([]string{
					`{"index":{"_index":"items","_id":"2"}}`,
					`{"name":"pear","price":80}`,
					`{"index":{"_index":"items","_id":"1"}}`,
					`{"name":"apple","price":125}`,
				}, "\n") + "\n"
				actionDocSplit := strings.Join([]string{
					`{"index":{"_index":"items","_id":"2"}}`,
					`{"name":"apple","price":120}`,
					`{"index":{"_index":"items","_id":"1"}}`,
					`{"name":"pear","price":80}`,
				}, "\n") + "\n"
				extraDoc := swapped + `{"index":{"_index":"items","_id":"3"}}` + "\n" + `{"name":"plum","price":50}` + "\n"

				for _, ct := range []string{"application/x-ndjson", "application/json"} {
					t.Run(ct, func(t *testing.T) {
						_, res := evalBody(t, "/_bulk", ct, rec, swapped, false)
						if res.kind != dynAppMade {
							t.Fatalf("swapped _bulk (%s) must be served as app-made, got kind=%v reason=%v", ct, res.kind, res.reason)
						}
						_, resPrice := evalBody(t, "/_bulk", ct, rec, priceChanged, false)
						if resPrice.kind != dynDifferent {
							t.Fatalf("swapped _bulk with changed price (%s) must be refused, got kind=%v", ct, resPrice.kind)
						}
						_, resSplit := evalBody(t, "/_bulk", ct, rec, actionDocSplit, false)
						if resSplit.kind != dynDifferent {
							t.Fatalf("swapped _bulk with mismatched action+doc (%s) must be refused, got kind=%v", ct, resSplit.kind)
						}
						_, resExtra := evalBody(t, "/_bulk", ct, rec, extraDoc, false)
						if resExtra.kind != dynDifferent {
							t.Fatalf("_bulk with extra document (%s) must be refused, got kind=%v", ct, resExtra.kind)
						}
					})
				}
			})

			t.Run("ndjson_es_bulk_mixed_delete_and_dynamic_uuid", func(t *testing.T) {
				rec := strings.Join([]string{
					`{"index":{"_index":"orders","_id":"10"}}`,
					`{"sku":"book","price":42,"trace":"550e8400-e29b-41d4-a716-446655440001"}`,
					`{"delete":{"_index":"orders","_id":"99"}}`,
					`{"update":{"_index":"orders","_id":"11"}}`,
					`{"doc":{"sku":"pen","price":7,"trace":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}}`,
				}, "\n") + "\n"
				liveSwapped := strings.Join([]string{
					`{"update":{"_index":"orders","_id":"11"}}`,
					`{"doc":{"sku":"pen","price":7,"trace":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}}`,
					`{"index":{"_index":"orders","_id":"10"}}`,
					`{"sku":"book","price":42,"trace":"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"}`,
					`{"delete":{"_index":"orders","_id":"99"}}`,
				}, "\n") + "\n"
				liveWrongDelete := strings.Join([]string{
					`{"update":{"_index":"orders","_id":"11"}}`,
					`{"doc":{"sku":"pen","price":7,"trace":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}}`,
					`{"index":{"_index":"orders","_id":"10"}}`,
					`{"sku":"book","price":42,"trace":"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"}`,
					`{"delete":{"_index":"orders","_id":"100"}}`,
				}, "\n") + "\n"

				_, res := evalBody(t, "/_bulk", "application/x-ndjson", rec, liveSwapped, false)
				if res.kind != dynAppMade {
					t.Fatalf("mixed index/update/delete swapped with fresh UUIDs must serve, got kind=%v reason=%v", res.kind, res.reason)
				}
				_, resBad := evalBody(t, "/_bulk", "application/x-ndjson", rec, liveWrongDelete, false)
				if resBad.kind != dynDifferent {
					t.Fatalf("mixed _bulk with changed delete _id must refuse, got kind=%v", resBad.kind)
				}
			})

			t.Run("ndjson_plain_lines_swapped_and_over_64_cap", func(t *testing.T) {
				rec := "{\"id\":\"a\",\"total\":10}\n{\"id\":\"b\",\"total\":20}\n"
				live := "{\"id\":\"b\",\"total\":20}\n{\"id\":\"a\",\"total\":10}\n"
				bad := "{\"id\":\"b\",\"total\":21}\n{\"id\":\"a\",\"total\":10}\n"

				_, res := evalBody(t, "/events", "application/x-ndjson", rec, live, false)
				if res.kind != dynAppMade {
					t.Fatalf("swapped plain NDJSON lines must serve, got kind=%v", res.kind)
				}
				_, resBad := evalBody(t, "/events", "application/x-ndjson", rec, bad, false)
				if resBad.kind != dynDifferent {
					t.Fatalf("plain NDJSON with changed total must refuse, got kind=%v", resBad.kind)
				}

				// Over 64 exact-equal swapped items cancel in O(n) and stay app-made.
				var recExact, liveExact strings.Builder
				for i := 0; i < 70; i++ {
					fmt.Fprintf(&recExact, "{\"id\":%d,\"price\":%d}\n", i+1, (i+1)*10)
				}
				for i := 69; i >= 0; i-- {
					fmt.Fprintf(&liveExact, "{\"id\":%d,\"price\":%d}\n", i+1, (i+1)*10)
				}
				_, res70 := evalBody(t, "/events", "application/x-ndjson", recExact.String(), liveExact.String(), false)
				if res70.kind != dynAppMade {
					t.Fatalf("70 exact-equal swapped NDJSON items must cancel and serve as app-made, got kind=%v", res70.kind)
				}

				// Over 64 unmatched (fresh UUIDs) swapped items hit the 64-item cap:
				// served as dynUnclear (with one notice) in replay mode, and still
				// refused under MockReplay (allowUnclear=false).
				var recDyn, liveDyn strings.Builder
				for i := 0; i < 66; i++ {
					fmt.Fprintf(&recDyn, "{\"id\":%d,\"req\":\"11111111-1111-4111-8111-%012d\"}\n", i+1, i+1)
				}
				for i := 65; i >= 0; i-- {
					fmt.Fprintf(&liveDyn, "{\"id\":%d,\"req\":\"22222222-2222-4222-8222-%012d\"}\n", i+1, i+1)
				}
				candCap, resCap := evalBody(t, "/events", "application/x-ndjson", recDyn.String(), liveDyn.String(), false)
				if resCap.kind != dynUnclear || !candCap.anyUnclear {
					t.Fatalf("66 unmatched swapped NDJSON items must be unclear (served with notice), got kind=%v anyUnclear=%v", resCap.kind, candCap.anyUnclear)
				}
				_, resCapMR := evalBody(t, "/events", "application/x-ndjson", recDyn.String(), liveDyn.String(), true)
				if resCapMR.kind != dynDifferent {
					t.Fatalf("66 unmatched swapped NDJSON items under MockReplay must refuse, got kind=%v", resCapMR.kind)
				}

				// Over 64 unmatched (fresh UUIDs) swapped numbered form items also
				// yield dynUnclear in replay mode and refuse under MockReplay.
				recFormShuf := url.Values{"Action": {"SendMessageBatch"}}
				liveFormShuf := url.Values{"Action": {"SendMessageBatch"}}
				for i := 1; i <= 66; i++ {
					recIdx := fmt.Sprintf("%d", i)
					liveIdx := fmt.Sprintf("%d", 67-i)
					recFormShuf.Set("SendMessageBatchRequestEntry."+recIdx+".Id", fmt.Sprintf("11111111-1111-4111-8111-%012d", i))
					recFormShuf.Set("SendMessageBatchRequestEntry."+recIdx+".MessageBody", fmt.Sprintf("price=%d", i*10))
					liveFormShuf.Set("SendMessageBatchRequestEntry."+liveIdx+".Id", fmt.Sprintf("22222222-2222-4222-8222-%012d", i))
					liveFormShuf.Set("SendMessageBatchRequestEntry."+liveIdx+".MessageBody", fmt.Sprintf("price=%d", i*10))
				}
				candFormShuf, resFormShuf := evalBody(t, "/queue", "application/x-www-form-urlencoded", recFormShuf.Encode(), liveFormShuf.Encode(), false)
				if resFormShuf.kind != dynUnclear || !candFormShuf.anyUnclear {
					t.Fatalf("66 unmatched swapped numbered form items must be unclear (served with notice), got kind=%v anyUnclear=%v", resFormShuf.kind, candFormShuf.anyUnclear)
				}
				_, resFormShufMR := evalBody(t, "/queue", "application/x-www-form-urlencoded", recFormShuf.Encode(), liveFormShuf.Encode(), true)
				if resFormShufMR.kind != dynDifferent {
					t.Fatalf("66 unmatched swapped numbered form items under MockReplay must refuse, got kind=%v", resFormShufMR.kind)
				}

				// 66 same-order items with fresh UUIDs + 1 changed price MUST refuse
				// (must never slip through as dynUnclear above the 64-item cap).
				var recSameOrderND, livePriceChangedND strings.Builder
				for i := 0; i < 66; i++ {
					price := (i + 1) * 10
					fmt.Fprintf(&recSameOrderND, "{\"index\":{\"_index\":\"items\",\"_id\":\"%d\"}}\n{\"price\":%d,\"req\":\"11111111-1111-4111-8111-%012d\"}\n", i+1, price, i+1)
					livePrice := price
					if i == 33 {
						livePrice = price + 5
					}
					fmt.Fprintf(&livePriceChangedND, "{\"index\":{\"_index\":\"items\",\"_id\":\"%d\"}}\n{\"price\":%d,\"req\":\"22222222-2222-4222-8222-%012d\"}\n", i+1, livePrice, i+1)
				}
				_, resPriceCapND := evalBody(t, "/_bulk", "application/x-ndjson", recSameOrderND.String(), livePriceChangedND.String(), false)
				if resPriceCapND.kind != dynDifferent {
					t.Fatalf("66 same-order _bulk items with fresh UUIDs and 1 changed price must refuse, got kind=%v", resPriceCapND.kind)
				}

				// 66 same-order numbered form items with fresh UUIDs + 1 changed price
				// MUST also fail closed.
				recFormCap := url.Values{"Action": {"SendMessageBatch"}}
				liveFormCap := url.Values{"Action": {"SendMessageBatch"}}
				for i := 1; i <= 66; i++ {
					idx := fmt.Sprintf("%d", i)
					recFormCap.Set("SendMessageBatchRequestEntry."+idx+".Id", fmt.Sprintf("11111111-1111-4111-8111-%012d", i))
					recFormCap.Set("SendMessageBatchRequestEntry."+idx+".MessageBody", fmt.Sprintf("price=%d", i*10))
					liveFormCap.Set("SendMessageBatchRequestEntry."+idx+".Id", fmt.Sprintf("22222222-2222-4222-8222-%012d", i))
					body := fmt.Sprintf("price=%d", i*10)
					if i == 40 {
						body = fmt.Sprintf("price=%d", i*10+5)
					}
					liveFormCap.Set("SendMessageBatchRequestEntry."+idx+".MessageBody", body)
				}
				_, resPriceCapForm := evalBody(t, "/queue", "application/x-www-form-urlencoded", recFormCap.Encode(), liveFormCap.Encode(), false)
				if resPriceCapForm.kind != dynDifferent {
					t.Fatalf("66 same-order numbered form items with fresh UUIDs and 1 changed price must refuse, got kind=%v", resPriceCapForm.kind)
				}

				// Canceled context must fail closed (never dynUnclear).
				cctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, resCancelND := evalBodyCtx(t, cctx, "/events", "application/x-ndjson", rec, live, false)
				if resCancelND.kind != dynDifferent {
					t.Fatalf("canceled context on NDJSON reorder must refuse, got kind=%v", resCancelND.kind)
				}
				recFormSimple := "items.1=apple&items.2=pear"
				liveFormSimple := "items.1=pear&items.2=apple"
				_, resCancelForm := evalBodyCtx(t, cctx, "/form", "application/x-www-form-urlencoded", recFormSimple, liveFormSimple, false)
				if resCancelForm.kind != dynDifferent {
					t.Fatalf("canceled context on numbered form reorder must refuse, got kind=%v", resCancelForm.kind)
				}
			})

			t.Run("numbered_form_sns_publish_batch_and_sqs_and_bracketed", func(t *testing.T) {
				makeSNS := func(action, topic string, entries [][2]string) string {
					v := url.Values{}
					v.Set("Action", action)
					v.Set("Version", "2010-03-31")
					v.Set("TopicArn", topic)
					for i, e := range entries {
						idx := fmt.Sprintf("%d", i+1)
						v.Set("PublishBatchRequestEntries.member."+idx+".Id", e[0])
						v.Set("PublishBatchRequestEntries.member."+idx+".Message", e[1])
					}
					return v.Encode()
				}
				const topic = "arn:aws:sns:us-east-1:123456789012:orders"
				recSNS := makeSNS("PublishBatch", topic, [][2]string{{"e1", `{"item":"apple","price":120}`}, {"e2", `{"item":"pear","price":80}`}})
				swapSNS := makeSNS("PublishBatch", topic, [][2]string{{"e2", `{"item":"pear","price":80}`}, {"e1", `{"item":"apple","price":120}`}})
				priceSNS := makeSNS("PublishBatch", topic, [][2]string{{"e2", `{"item":"pear","price":80}`}, {"e1", `{"item":"apple","price":125}`}})
				actionSNS := makeSNS("Publish", topic, [][2]string{{"e2", `{"item":"pear","price":80}`}, {"e1", `{"item":"apple","price":120}`}})
				extraSNS := makeSNS("PublishBatch", topic, [][2]string{{"e2", `{"item":"pear","price":80}`}, {"e1", `{"item":"apple","price":120}`}, {"e3", `{"item":"plum","price":50}`}})

				_, res := evalBody(t, "/", "application/x-www-form-urlencoded", recSNS, swapSNS, false)
				if res.kind != dynAppMade {
					t.Fatalf("swapped SNS PublishBatch must serve as app-made, got kind=%v reason=%v", res.kind, res.reason)
				}
				_, resPrice := evalBody(t, "/", "application/x-www-form-urlencoded", recSNS, priceSNS, false)
				if resPrice.kind != dynDifferent {
					t.Fatalf("swapped SNS PublishBatch with changed message price must refuse, got kind=%v", resPrice.kind)
				}
				_, resAction := evalBody(t, "/", "application/x-www-form-urlencoded", recSNS, actionSNS, false)
				if resAction.kind != dynDifferent {
					t.Fatalf("swapped SNS PublishBatch with changed Action must refuse, got kind=%v", resAction.kind)
				}
				_, resExtra := evalBody(t, "/", "application/x-www-form-urlencoded", recSNS, extraSNS, false)
				if resExtra.kind != dynDifferent {
					t.Fatalf("SNS PublishBatch with extra entry must refuse, got kind=%v", resExtra.kind)
				}

				// SQS SendMessageBatch swapped with fresh per-call UUID Ids.
				recSQS := "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=550e8400-e29b-41d4-a716-446655440001&SendMessageBatchRequestEntry.1.MessageBody=alpha&SendMessageBatchRequestEntry.2.Id=6ba7b810-9dad-41d1-80b4-00c04fd430c8&SendMessageBatchRequestEntry.2.MessageBody=beta&Version=2012-11-05"
				liveSQS := "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d&SendMessageBatchRequestEntry.1.MessageBody=beta&SendMessageBatchRequestEntry.2.Id=1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed&SendMessageBatchRequestEntry.2.MessageBody=alpha&Version=2012-11-05"
				badSQS := "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d&SendMessageBatchRequestEntry.1.MessageBody=beta&SendMessageBatchRequestEntry.2.Id=1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed&SendMessageBatchRequestEntry.2.MessageBody=gamma&Version=2012-11-05"

				_, resSQS := evalBody(t, "/queue", "application/x-www-form-urlencoded", recSQS, liveSQS, false)
				if resSQS.kind != dynAppMade {
					t.Fatalf("swapped SQS SendMessageBatch with fresh UUID Ids must serve, got kind=%v reason=%v", resSQS.kind, resSQS.reason)
				}
				_, resBadSQS := evalBody(t, "/queue", "application/x-www-form-urlencoded", recSQS, badSQS, false)
				if resBadSQS.kind != dynDifferent {
					t.Fatalf("swapped SQS SendMessageBatch with changed MessageBody must refuse, got kind=%v", resBadSQS.kind)
				}

				// Bracketed form array (Stripe/Rails style) swapped vs price changed,
				// including nested bracketed keys like order[line_items][0][price].
				recBr := "currency=usd&line_items%5B0%5D%5Bname%5D=apple&line_items%5B0%5D%5Bprice%5D=120&line_items%5B1%5D%5Bname%5D=pear&line_items%5B1%5D%5Bprice%5D=80"
				swapBr := "currency=usd&line_items%5B0%5D%5Bname%5D=pear&line_items%5B0%5D%5Bprice%5D=80&line_items%5B1%5D%5Bname%5D=apple&line_items%5B1%5D%5Bprice%5D=120"
				badBr := "currency=usd&line_items%5B0%5D%5Bname%5D=pear&line_items%5B0%5D%5Bprice%5D=80&line_items%5B1%5D%5Bname%5D=apple&line_items%5B1%5D%5Bprice%5D=999"

				_, resBr := evalBody(t, "/v1/checkout", "application/x-www-form-urlencoded", recBr, swapBr, false)
				if resBr.kind != dynAppMade {
					t.Fatalf("swapped bracketed form items must serve, got kind=%v", resBr.kind)
				}
				_, resBadBr := evalBody(t, "/v1/checkout", "application/x-www-form-urlencoded", recBr, badBr, false)
				if resBadBr.kind != dynDifferent {
					t.Fatalf("swapped bracketed form items with changed price must refuse, got kind=%v", resBadBr.kind)
				}

				recNested := "currency=usd&order%5Bline_items%5D%5B0%5D%5Bname%5D=apple&order%5Bline_items%5D%5B0%5D%5Bprice%5D=120&order%5Bline_items%5D%5B1%5D%5Bname%5D=pear&order%5Bline_items%5D%5B1%5D%5Bprice%5D=80"
				swapNested := "currency=usd&order%5Bline_items%5D%5B0%5D%5Bname%5D=pear&order%5Bline_items%5D%5B0%5D%5Bprice%5D=80&order%5Bline_items%5D%5B1%5D%5Bname%5D=apple&order%5Bline_items%5D%5B1%5D%5Bprice%5D=120"
				badNested := "currency=usd&order%5Bline_items%5D%5B0%5D%5Bname%5D=pear&order%5Bline_items%5D%5B0%5D%5Bprice%5D=80&order%5Bline_items%5D%5B1%5D%5Bname%5D=apple&order%5Bline_items%5D%5B1%5D%5Bprice%5D=999"
				_, resNested := evalBody(t, "/v1/checkout", "application/x-www-form-urlencoded", recNested, swapNested, false)
				if resNested.kind != dynAppMade {
					t.Fatalf("swapped nested bracketed form items must serve, got kind=%v", resNested.kind)
				}
				_, resBadNested := evalBody(t, "/v1/checkout", "application/x-www-form-urlencoded", recNested, badNested, false)
				if resBadNested.kind != dynDifferent {
					t.Fatalf("swapped nested bracketed form items with changed price must refuse, got kind=%v", resBadNested.kind)
				}
			})

			t.Run("in_order_unclear_preserved_and_no_spurious_reordered_field", func(t *testing.T) {
				// Equal non-numbered keys (Action/Version) plus swapped items differing
				// only in clock-moved timestamps must NOT pollute cand.fields with a
				// spurious "body" ("reordered") non-time diff.
				tRec := t0.Format(time.RFC3339)
				tLive := t0.Add(24 * time.Hour).Format(time.RFC3339)
				rec := "Action=PutMetricData&MetricData.member.1.MetricName=cpu&MetricData.member.1.Timestamp=" + url.QueryEscape(tRec) +
					"&MetricData.member.2.MetricName=mem&MetricData.member.2.Timestamp=" + url.QueryEscape(tRec)
				live := "Action=PutMetricData&MetricData.member.1.MetricName=mem&MetricData.member.1.Timestamp=" + url.QueryEscape(tLive) +
					"&MetricData.member.2.MetricName=cpu&MetricData.member.2.Timestamp=" + url.QueryEscape(tLive)
				cand, res := evalBody(t, "/cw", "application/x-www-form-urlencoded", rec, live, false)
				if res.kind != dynAppMade {
					t.Fatalf("swapped CloudWatch batch with moved timestamps must serve, got kind=%v", res.kind)
				}
				if !cand.allTimeDiffs {
					t.Fatalf("equal non-numbered form keys must not pollute fields with non-time diff: fields=%v", cand.fields)
				}

				// In-order Unclear dynamic form key inside a numbered form must NOT be
				// refused when numbered-group fallback rejects missing/extra keys.
				recDynKey := "Action=Send&entries.1.k_aaaa1111bbbb=hello&entries.2.name=world"
				liveDynKey := "Action=Send&entries.1.k_cccc2222dddd=hello&entries.2.name=world"
				_, resInOrder := evalBody(t, "/dyn", "application/x-www-form-urlencoded", recDynKey, liveDynKey, false)
				if resInOrder.kind == dynDifferent {
					t.Fatalf("valid in-order unclear dynamic form key must stay served, got refused reason=%v", resInOrder.reason)
				}
			})

			t.Run("end_to_end_strictMatch_ndjson_and_sns_form", func(t *testing.T) {
				recND := "{\"index\":{\"_index\":\"items\",\"_id\":\"1\"}}\n{\"name\":\"apple\",\"price\":120}\n{\"index\":{\"_index\":\"items\",\"_id\":\"2\"}}\n{\"name\":\"pear\",\"price\":80}\n"
				swapND := "{\"index\":{\"_index\":\"items\",\"_id\":\"2\"}}\n{\"name\":\"pear\",\"price\":80}\n{\"index\":{\"_index\":\"items\",\"_id\":\"1\"}}\n{\"name\":\"apple\",\"price\":120}\n"
				badND := "{\"index\":{\"_index\":\"items\",\"_id\":\"2\"}}\n{\"name\":\"pear\",\"price\":80}\n{\"index\":{\"_index\":\"items\",\"_id\":\"1\"}}\n{\"name\":\"apple\",\"price\":125}\n"
				mND := recorded("es-bulk", "/_bulk", map[string]string{"Content-Type": "application/x-ndjson"}, recND)
				if got, diag := strictMatch(t, sent("/_bulk", map[string]string{"Content-Type": "application/x-ndjson"}, swapND), nil, nil, nil, mND); got == nil {
					t.Fatalf("strictMatch must serve swapped _bulk NDJSON: %v", differs(diag))
				}
				if got, _ := strictMatch(t, sent("/_bulk", map[string]string{"Content-Type": "application/x-ndjson"}, badND), nil, nil, nil, mND); got != nil {
					t.Fatalf("strictMatch must refuse swapped _bulk NDJSON with changed price")
				}

				recSNS := "Action=PublishBatch&PublishBatchRequestEntries.member.1.Id=e1&PublishBatchRequestEntries.member.1.Message=apple&PublishBatchRequestEntries.member.2.Id=e2&PublishBatchRequestEntries.member.2.Message=pear&TopicArn=arn%3Aaws%3Asns%3Aus-east-1%3A123%3At&Version=2010-03-31"
				swapSNS := "Action=PublishBatch&PublishBatchRequestEntries.member.1.Id=e2&PublishBatchRequestEntries.member.1.Message=pear&PublishBatchRequestEntries.member.2.Id=e1&PublishBatchRequestEntries.member.2.Message=apple&TopicArn=arn%3Aaws%3Asns%3Aus-east-1%3A123%3At&Version=2010-03-31"
				badSNS := "Action=PublishBatch&PublishBatchRequestEntries.member.1.Id=e2&PublishBatchRequestEntries.member.1.Message=pear&PublishBatchRequestEntries.member.2.Id=e1&PublishBatchRequestEntries.member.2.Message=orange&TopicArn=arn%3Aaws%3Asns%3Aus-east-1%3A123%3At&Version=2010-03-31"
				mSNS := recorded("sns-batch", "/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, recSNS)
				if got, diag := strictMatch(t, sent("/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, swapSNS), nil, nil, nil, mSNS); got == nil {
					t.Fatalf("strictMatch must serve swapped SNS PublishBatch: %v", differs(diag))
				}
				if got, _ := strictMatch(t, sent("/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, badSNS), nil, nil, nil, mSNS); got != nil {
					t.Fatalf("strictMatch must refuse swapped SNS PublishBatch with changed Message")
				}
			})

			t.Run("noise_detection_on_swapped_numbered_forms_persists_zero_noise", func(t *testing.T) {
				cases := []struct {
					name     string
					path     string
					recBody  string
					liveBody string
				}{
					{
						name:     "sqs_swapped_entries",
						path:     "/queue",
						recBody:  "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=550e8400-e29b-41d4-a716-446655440001&SendMessageBatchRequestEntry.1.MessageBody=alpha&SendMessageBatchRequestEntry.2.Id=6ba7b810-9dad-41d1-80b4-00c04fd430c8&SendMessageBatchRequestEntry.2.MessageBody=beta&Version=2012-11-05",
						liveBody: "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d&SendMessageBatchRequestEntry.1.MessageBody=beta&SendMessageBatchRequestEntry.2.Id=1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed&SendMessageBatchRequestEntry.2.MessageBody=alpha&Version=2012-11-05",
					},
					{
						name:     "stripe_swapped_line_items",
						path:     "/v1/checkout",
						recBody:  "currency=usd&line_items%5B0%5D%5Bname%5D=apple&line_items%5B0%5D%5Bprice%5D=120&line_items%5B1%5D%5Bname%5D=pear&line_items%5B1%5D%5Bprice%5D=80",
						liveBody: "currency=usd&line_items%5B0%5D%5Bname%5D=pear&line_items%5B0%5D%5Bprice%5D=80&line_items%5B1%5D%5Bname%5D=apple&line_items%5B1%5D%5Bprice%5D=120",
					},
				}

				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						cand, res := evalBody(t, tc.path, "application/x-www-form-urlencoded", tc.recBody, tc.liveBody, false)
						if res.kind != dynAppMade {
							t.Fatalf("%s: expected dynAppMade, got kind=%v reason=%v", tc.name, res.kind, res.reason)
						}
						if !cand.bodyReordered {
							t.Fatalf("%s: expected cand.bodyReordered=true", tc.name)
						}

						m := recorded(tc.name, tc.path, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, tc.recBody)
						m.Spec.ReqTimestampMock = t0
						in := sent(tc.path, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, tc.liveBody)
						live := destination{host: "api.local"}
						n := strictNoise{noiseEngine: mocknoise.New(nil, true, false)}
						if d := strictNoiseDetectServedDynamicBody(t.Context(), in, live, m, n, dynamicval.Options{}, cand); len(d) != 0 {
							t.Fatalf("%s: strictNoiseDetectServedDynamicBody must return nil for reordered body, got %v", tc.name, d)
						}

						db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
						hn := models.ProvenFlakyPresenceExcusedHeaderNoise()
						ok, stub, diag, err := newHTTP().match(t.Context(), in, db, hn, nil, nil, true, true, false, true, true)
						if err != nil {
							t.Fatalf("%s: match error: %v", tc.name, err)
						}
						if !ok || stub == nil {
							t.Fatalf("%s: expected match with noise detection ON, diag=%v", tc.name, differs(diag))
						}
						if len(m.Spec.ReqBodyNoise) != 0 {
							t.Fatalf("%s: must persist 0 ReqBodyNoise on mock, got %v", tc.name, m.Spec.ReqBodyNoise)
						}
						if db.updateUnFilteredMockNew != nil && len(db.updateUnFilteredMockNew.Spec.ReqBodyNoise) != 0 {
							t.Fatalf("%s: must persist 0 ReqBodyNoise in db update, got %v", tc.name, db.updateUnFilteredMockNew.Spec.ReqBodyNoise)
						}
					})
				}
			})

			t.Run("swapped_exact_equal_same_uuids_produces_zero_inverted_pairs", func(t *testing.T) {
				const uuidA = "550e8400-e29b-41d4-a716-446655440001"
				const uuidB = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"

				recND := fmt.Sprintf("{\"id\":\"%s\",\"status\":\"ok\"}\n{\"id\":\"%s\",\"status\":\"ok\"}\n", uuidA, uuidB)
				swapND := fmt.Sprintf("{\"id\":\"%s\",\"status\":\"ok\"}\n{\"id\":\"%s\",\"status\":\"ok\"}\n", uuidB, uuidA)
				candND, resND := evalBody(t, "/events", "application/x-ndjson", recND, swapND, false)
				if resND.kind != dynAppMade {
					t.Fatalf("swapped exact-equal NDJSON with same UUIDs must serve, got kind=%v", resND.kind)
				}
				if !candND.bodyReordered {
					t.Fatalf("swapped exact-equal NDJSON with same UUIDs must set bodyReordered=true")
				}
				if len(candND.pairs) != 0 {
					t.Fatalf("swapped exact-equal NDJSON must produce 0 inverted pairs, got %+v", candND.pairs)
				}

				recForm := "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=" + uuidA + "&SendMessageBatchRequestEntry.1.MessageBody=same&SendMessageBatchRequestEntry.2.Id=" + uuidB + "&SendMessageBatchRequestEntry.2.MessageBody=same"
				swapForm := "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=" + uuidB + "&SendMessageBatchRequestEntry.1.MessageBody=same&SendMessageBatchRequestEntry.2.Id=" + uuidA + "&SendMessageBatchRequestEntry.2.MessageBody=same"
				candForm, resForm := evalBody(t, "/queue", "application/x-www-form-urlencoded", recForm, swapForm, false)
				if resForm.kind != dynAppMade {
					t.Fatalf("swapped exact-equal numbered form with same UUIDs must serve, got kind=%v", resForm.kind)
				}
				if !candForm.bodyReordered {
					t.Fatalf("swapped exact-equal numbered form with same UUIDs must set bodyReordered=true")
				}
				if len(candForm.pairs) != 0 {
					t.Fatalf("swapped exact-equal numbered form must produce 0 inverted pairs, got %+v", candForm.pairs)
				}
			})

			t.Run("bijection_duplicate_items_refused_exact_and_dynamic", func(t *testing.T) {
				// Exact [A, A] vs [A, B] for NDJSON and numbered forms.
				recND := "{\"item\":\"apple\",\"price\":10}\n{\"item\":\"apple\",\"price\":10}\n"
				liveND := "{\"item\":\"apple\",\"price\":10}\n{\"item\":\"pear\",\"price\":20}\n"
				if _, res := evalBody(t, "/events", "application/x-ndjson", recND, liveND, false); res.kind != dynDifferent {
					t.Fatalf("NDJSON [A,A] vs [A,B] exact must refuse, got kind=%v", res.kind)
				}

				// Dynamic UUID [A+u1, A+u2] vs [A+u3, B+u4] for NDJSON.
				recNDDyn := "{\"item\":\"apple\",\"req\":\"550e8400-e29b-41d4-a716-446655440001\"}\n{\"item\":\"apple\",\"req\":\"6ba7b810-9dad-41d1-80b4-00c04fd430c8\"}\n"
				liveNDDyn := "{\"item\":\"apple\",\"req\":\"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d\"}\n{\"item\":\"pear\",\"req\":\"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed\"}\n"
				if _, res := evalBody(t, "/events", "application/x-ndjson", recNDDyn, liveNDDyn, false); res.kind != dynDifferent {
					t.Fatalf("NDJSON [A,A] vs [A,B] with fresh UUIDs must refuse, got kind=%v", res.kind)
				}

				// Exact [A, A] vs [A, B] for numbered form.
				recForm := "Action=Send&entries.1.item=apple&entries.2.item=apple"
				liveForm := "Action=Send&entries.1.item=apple&entries.2.item=pear"
				if _, res := evalBody(t, "/form", "application/x-www-form-urlencoded", recForm, liveForm, false); res.kind != dynDifferent {
					t.Fatalf("numbered form [A,A] vs [A,B] exact must refuse, got kind=%v", res.kind)
				}

				// Dynamic UUID [A+u1, A+u2] vs [A+u3, B+u4] for numbered form.
				recFormDyn := "Action=Send&entries.1.id=550e8400-e29b-41d4-a716-446655440001&entries.1.item=apple&entries.2.id=6ba7b810-9dad-41d1-80b4-00c04fd430c8&entries.2.item=apple"
				liveFormDyn := "Action=Send&entries.1.id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d&entries.1.item=apple&entries.2.id=1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed&entries.2.item=pear"
				if _, res := evalBody(t, "/form", "application/x-www-form-urlencoded", recFormDyn, liveFormDyn, false); res.kind != dynDifferent {
					t.Fatalf("numbered form [A,A] vs [A,B] with fresh UUIDs must refuse, got kind=%v", res.kind)
				}
			})

			t.Run("non_batch_numbered_keys_swapped_refused", func(t *testing.T) {
				recPlain := "address1=Main&address2=Apt"
				livePlain := "address1=Apt&address2=Main"
				if _, res := evalBody(t, "/profile", "application/x-www-form-urlencoded", recPlain, livePlain, false); res.kind != dynDifferent {
					t.Fatalf("swapped non-batch numbered keys address1/address2 must refuse, got kind=%v", res.kind)
				}
				recSpaced := "address1=123+Main&address2=Apt+4"
				liveSpaced := "address1=Apt+4&address2=123+Main"
				rf, _ := url.ParseQuery(recSpaced)
				lf, _ := url.ParseQuery(liveSpaced)
				if hasNumberedFormGroups(rf, lf) {
					t.Fatalf("address1/address2 must not be grouped as numbered form batch")
				}
				cand, res := evalBody(t, "/profile", "application/x-www-form-urlencoded", recSpaced, liveSpaced, false)
				if cand.bodyReordered || res.kind == dynAppMade {
					t.Fatalf("swapped address1/address2 must not be served as reordered batch, got kind=%v reordered=%v", res.kind, cand.bodyReordered)
				}
				if _, resMR := evalBody(t, "/profile", "application/x-www-form-urlencoded", recSpaced, liveSpaced, true); resMR.kind != dynDifferent {
					t.Fatalf("swapped address1/address2 under MockReplay must refuse, got kind=%v", resMR.kind)
				}
			})

			t.Run("json_in_string_message_with_dynamic_uuid_timestamp_and_business_price", func(t *testing.T) {
				tRec := t0.Format(time.RFC3339)
				tLive := t0.Add(24 * time.Hour).Format(time.RFC3339)
				makeForm := func(e1, e2 string) string {
					v := url.Values{}
					v.Set("Action", "PublishBatch")
					v.Set("PublishBatchRequestEntries.member.1.Id", "e1")
					v.Set("PublishBatchRequestEntries.member.1.Message", e1)
					v.Set("PublishBatchRequestEntries.member.2.Id", "e2")
					v.Set("PublishBatchRequestEntries.member.2.Message", e2)
					return v.Encode()
				}
				recMsg1 := fmt.Sprintf(`{"item":"apple","price":120,"req":"550e8400-e29b-41d4-a716-446655440001","ts":"%s"}`, tRec)
				recMsg2 := fmt.Sprintf(`{"item":"pear","price":80,"req":"6ba7b810-9dad-41d1-80b4-00c04fd430c8","ts":"%s"}`, tRec)
				liveMsg1 := fmt.Sprintf(`{"item":"pear","price":80,"req":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","ts":"%s"}`, tLive)
				liveMsg2 := fmt.Sprintf(`{"item":"apple","price":120,"req":"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed","ts":"%s"}`, tLive)
				badMsg2 := fmt.Sprintf(`{"item":"apple","price":125,"req":"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed","ts":"%s"}`, tLive)

				rec := makeForm(recMsg1, recMsg2)
				// Swap Ids along with Messages so entries swap as whole items.
				vSwap := url.Values{}
				vSwap.Set("Action", "PublishBatch")
				vSwap.Set("PublishBatchRequestEntries.member.1.Id", "e2")
				vSwap.Set("PublishBatchRequestEntries.member.1.Message", liveMsg1)
				vSwap.Set("PublishBatchRequestEntries.member.2.Id", "e1")
				vSwap.Set("PublishBatchRequestEntries.member.2.Message", liveMsg2)
				swap := vSwap.Encode()

				vBad := url.Values{}
				vBad.Set("Action", "PublishBatch")
				vBad.Set("PublishBatchRequestEntries.member.1.Id", "e2")
				vBad.Set("PublishBatchRequestEntries.member.1.Message", liveMsg1)
				vBad.Set("PublishBatchRequestEntries.member.2.Id", "e1")
				vBad.Set("PublishBatchRequestEntries.member.2.Message", badMsg2)
				bad := vBad.Encode()

				if _, res := evalBody(t, "/", "application/x-www-form-urlencoded", rec, swap, false); res.kind != dynAppMade {
					t.Fatalf("swapped JSON-in-string Message with fresh UUID+ts must serve, got kind=%v reason=%v", res.kind, res.reason)
				}
				if _, res := evalBody(t, "/", "application/x-www-form-urlencoded", rec, bad, false); res.kind != dynDifferent {
					t.Fatalf("swapped JSON-in-string Message with changed price must refuse, got kind=%v", res.kind)
				}
			})

			t.Run("heterogeneous_key_sets_across_batch_entries", func(t *testing.T) {
				rec := strings.Join([]string{
					"Action=PublishBatch",
					"PublishBatchRequestEntries.member.1.Id=e1",
					"PublishBatchRequestEntries.member.1.Message=apple",
					"PublishBatchRequestEntries.member.1.MessageAttributes.entry.1.Name=env",
					"PublishBatchRequestEntries.member.1.MessageAttributes.entry.1.Value.StringValue=prod",
					"PublishBatchRequestEntries.member.2.Id=e2",
					"PublishBatchRequestEntries.member.2.Message=pear",
				}, "&")
				swap := strings.Join([]string{
					"Action=PublishBatch",
					"PublishBatchRequestEntries.member.1.Id=e2",
					"PublishBatchRequestEntries.member.1.Message=pear",
					"PublishBatchRequestEntries.member.2.Id=e1",
					"PublishBatchRequestEntries.member.2.Message=apple",
					"PublishBatchRequestEntries.member.2.MessageAttributes.entry.1.Name=env",
					"PublishBatchRequestEntries.member.2.MessageAttributes.entry.1.Value.StringValue=prod",
				}, "&")
				droppedAttr := strings.Join([]string{
					"Action=PublishBatch",
					"PublishBatchRequestEntries.member.1.Id=e2",
					"PublishBatchRequestEntries.member.1.Message=pear",
					"PublishBatchRequestEntries.member.2.Id=e1",
					"PublishBatchRequestEntries.member.2.Message=apple",
				}, "&")

				if _, res := evalBody(t, "/", "application/x-www-form-urlencoded", rec, swap, false); res.kind != dynAppMade {
					t.Fatalf("swapped heterogeneous batch entries must serve, got kind=%v reason=%v", res.kind, res.reason)
				}
				if _, res := evalBody(t, "/", "application/x-www-form-urlencoded", rec, droppedAttr, false); res.kind != dynDifferent {
					t.Fatalf("heterogeneous batch with dropped attribute must refuse, got kind=%v", res.kind)
				}
			})

			t.Run("dot_vs_bracket_key_collision_refused", func(t *testing.T) {
				rec1 := "items.1=a&items%5B1%5D=b"
				bad1 := "items.1=a&items%5B1%5D=CHANGED"
				if _, res := evalBody(t, "/col", "application/x-www-form-urlencoded", rec1, bad1, false); res.kind != dynDifferent {
					t.Fatalf("dot vs bracket single-slot collision with changed value must refuse, got kind=%v", res.kind)
				}

				rec2 := "items.1=a&items.2=c&items%5B1%5D=b&items%5B2%5D=d"
				bad2 := "items.1=c&items.2=a&items%5B1%5D=CHANGED&items%5B2%5D=d"
				if _, res := evalBody(t, "/col", "application/x-www-form-urlencoded", rec2, bad2, false); res.kind != dynDifferent {
					t.Fatalf("dot vs bracket multi-slot collision with changed value must refuse, got kind=%v", res.kind)
				}

				recCross := "items.1=a&items.2=b"
				liveCross := "items%5B1%5D=a&items%5B2%5D=b"
				candCross, resCross := evalBody(t, "/col", "application/x-www-form-urlencoded", recCross, liveCross, false)
				if candCross.bodyReordered || resCross.kind == dynAppMade {
					t.Fatalf("switching delimiter style dot vs bracket must not match as reordered batch, got kind=%v reordered=%v", resCross.kind, candCross.bodyReordered)
				}
				if _, resCrossMR := evalBody(t, "/col", "application/x-www-form-urlencoded", recCross, liveCross, true); resCrossMR.kind != dynDifferent {
					t.Fatalf("switching delimiter style dot vs bracket under MockReplay must refuse, got kind=%v", resCrossMR.kind)
				}

				// Duplicate suffix within the same group declines grouping and refuses.
				recDupSuf := "items.1=a&items.1.=b&items.2=c"
				badDupSuf := "items.1=a&items.1.=CHANGED&items.2=c"
				rfDup, _ := url.ParseQuery(recDupSuf)
				if _, _, ok := collectNumberedFormGroups(rfDup); ok {
					t.Fatalf("duplicate suffix within same numbered group must decline grouping")
				}
				if _, res := evalBody(t, "/col", "application/x-www-form-urlencoded", recDupSuf, badDupSuf, false); res.kind != dynDifferent {
					t.Fatalf("duplicate suffix with changed value must refuse, got kind=%v", res.kind)
				}
			})

			t.Run("in_order_numbered_group_with_dynamic_non_batch_not_marked_reordered", func(t *testing.T) {
				recForm := "Action=Send&RequestId=550e8400-e29b-41d4-a716-446655440000&entries.1.sku=SKU-A&entries.2.sku=SKU-B"
				liveForm := "Action=Send&RequestId=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d&entries.1.sku=SKU-A&entries.2.sku=SKU-B"
				rf, _ := url.ParseQuery(recForm)
				lf, _ := url.ParseQuery(liveForm)
				if _, _, reordered := formNumberedGroupsExactEqualReordered(rf, lf); reordered {
					t.Fatalf("strictly in-order numbered group must not be classified as reordered")
				}
				cand, res := evalBody(t, "/send", "application/x-www-form-urlencoded", recForm, liveForm, false)
				if res.kind != dynAppMade {
					t.Fatalf("in-order form with fresh RequestId UUID expected dynAppMade, got kind=%v", res.kind)
				}
				if cand.bodyReordered {
					t.Fatalf("in-order form must keep bodyReordered=false")
				}
			})

			t.Run("reordered_prose_form_never_persists_unclear_noise", func(t *testing.T) {
				recForm := "summary=" + url.QueryEscape("daily batch report ab12cd") +
					"&entries.1.note=" + url.QueryEscape("morning apple order") +
					"&entries.2.note=" + url.QueryEscape("evening pear order")
				liveForm := "summary=" + url.QueryEscape("weekly batch report ef34gh") +
					"&entries.1.note=" + url.QueryEscape("evening pear order") +
					"&entries.2.note=" + url.QueryEscape("morning apple order")
				cand, res := evalBody(t, "/notes", "application/x-www-form-urlencoded", recForm, liveForm, false)
				if res.kind != dynUnclear || !cand.bodyReordered {
					t.Fatalf("expected dynUnclear with bodyReordered=true, got kind=%v bodyReordered=%v", res.kind, cand.bodyReordered)
				}
				m := recorded("m-reordered-prose", "/notes", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, recForm)
				m.Spec.ReqTimestampMock = t0
				in := sent("/notes", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveForm)
				cand.mock = m
				n := strictNoise{noiseEngine: mocknoise.New(nil, true, false)}
				own := func(mm *models.Mock) bool { return mm == m }
				if got := newHTTP().learnedNoiseForDynamicUnclearPick(t.Context(), m, in, destination{host: "api.local"}, []*models.Mock{m}, []dynamicMatchCandidate{cand}, own, nil, n, dynamicval.Options{}, cand); len(got) != 0 {
					t.Fatalf("reordered prose form must not persist unclear noise, got %v", got)
				}
			})
		})
	}
}
