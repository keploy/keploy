package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"sync"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestStrictHTTP_ClosedReasonsValuesEchoAndLimits verifies end-to-end through
// the real MockManager that:
//   - Unclear whole text (email, SMS, multipart text, Prometheus metrics) is
//     served with one notice while a Different inside an embedded URL refuses.
//   - X-Amz-Copy-Source with fresh upload key/versionId is served and bound,
//     while static key swaps stay refused.
//   - Hash-routed URL fragments, unparseable multiline URL strings, userinfo,
//     and callback hosts go through dynamicval cleanly.
//   - Unsigned-trailer aws-chunked JSON/CSV and unparseable JSON bodies work.
//   - Multipart parts ignore non-meaning Content-Length/Content-MD5/Digest
//     headers while still refusing renamed fields.
//   - Plain sig query params and unchanged body-URL sig params go to dynamicval.
//   - XML with ISO-8859-1/windows-1252/HTML entities and XML 1.1 fallback work.
//   - Echo runs in one token-bounded pass (never chaining 23->24->25) and
//     escapes quotes/backslashes/newlines inside JSON responses.
//   - Forms handle unparseable ';' as Unclear and dynamic map keys (items[<id>]).
//   - Work/size limits serve equal calls without notice, fresh calls with
//     notice, and refuse proven business differences before the limit.
func TestStrictHTTP_ClosedReasonsValuesEchoAndLimits(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	const recU = "550e8400-e29b-41d4-a716-446655440901"
	const liveU = "7c9e6679-7425-40de-944b-e07fc1f90902"

	// 1. Unclear whole text: mail, Twilio SMS, multipart Mailgun, Prometheus metrics.
	var recMG, liveMG bytes.Buffer
	wRecMG := multipart.NewWriter(&recMG)
	_ = wRecMG.SetBoundary("mg-rec")
	_ = wRecMG.WriteField("to", "user@example.com")
	_ = wRecMG.WriteField("text", "Your code is 482910")
	_ = wRecMG.Close()
	wLiveMG := multipart.NewWriter(&liveMG)
	_ = wLiveMG.SetBoundary("mg-live")
	_ = wLiveMG.WriteField("to", "user@example.com")
	_ = wLiveMG.WriteField("text", "Your code is 739104")
	_ = wLiveMG.Close()

	mMail := makeDynHTTPMock("mail-html", http.MethodPost, "mail.local", "/v1/sendgrid", "application/json",
		`{"html":"<p>Order of 24 December 2026</p><a href=\"https://app.example.com/orders/`+recU+`\">view</a>"}`, `{"mail":"ok"}`, recAt)
	mSMSForm := makeDynHTTPMock("twilio-sms", http.MethodPost, "sms.local", "/v1/messages", "application/x-www-form-urlencoded",
		"To=%2B15550100&Body=Your+code+is+482910+or+open+https%3A%2F%2Fapp.example.com%2Fverify%3Ftoken%3D"+recU, `{"sms":"ok"}`, recAt)
	mMailgun := makeDynHTTPMock("mailgun-mp", http.MethodPost, "mg.local", "/v3/messages", "multipart/form-data; boundary=mg-rec",
		recMG.String(), `{"mg":"ok"}`, recAt)
	mProm := makeDynHTTPMock("prom-push", http.MethodPost, "prom.local", "/metrics/job/batch", "text/plain",
		"job_duration_seconds 3.52\n", `{"prom":"ok"}`, recAt)

	// 2. X-Amz-Copy-Source with dynamic UUID + versionId vs static /bucket/a -> /bucket/b.
	mCopyDyn := makeDynHTTPMock("s3-copy-dyn", http.MethodPut, "s3.local", "/bucket/final/"+recU+".pdf", "", "", `{"etag":"`+recU+`"}`, recAt)
	mCopyDyn.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "bucket/tmp/" + recU + ".pdf?versionId=v1-" + recU
	mCopyStatic := makeDynHTTPMock("s3-copy-static", http.MethodPut, "s3.local", "/bucket/fixed", "", "", `{"static":"ok"}`, recAt)
	mCopyStatic.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "/bucket/a"

	// 3. URL fragments, multiline Slack message, userinfo, callback host.
	mFrag := makeDynHTTPMock("url-frag-hash", http.MethodPost, "mail.local", "/v1/reset", "application/json",
		`{"reset_url":"https://app.example.com/#/reset?token=`+recU+`"}`, `{"frag":"ok"}`, recAt)
	mSlack := makeDynHTTPMock("slack-multiline", http.MethodPost, "hooks.local", "/v1/slack", "application/json",
		`{"text":"https://ci.example.com/builds/`+recU+`\nBuild passed"}`, `{"slack":"ok"}`, recAt)
	mUserDyn := makeDynHTTPMock("url-user-dyn", http.MethodPost, "api.local", "/v1/url-user-dyn", "application/json",
		`{"url":"https://`+recU+`@api.example.com/v1/hook"}`, `{"udyn":"ok"}`, recAt)
	mUserStatic := makeDynHTTPMock("url-user-static", http.MethodPost, "api.local", "/v1/url-user-static", "application/json",
		`{"url":"https://alice@api.example.com/v1/hook"}`, `{"ustatic":"ok"}`, recAt)

	// 4. AWS SDK v2 unsigned-trailer aws-chunked JSON & CSV + unparseable JSON.
	recJSONPayload := fmt.Sprintf(`{"id":%q,"at":"2026-12-24T12:00:00Z"}`, recU)
	recAWSJSON := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:aaaa==\r\n\r\n", len(recJSONPayload), recJSONPayload)
	mAWSUnsignedJSON := makeDynHTTPMock("s3-unsigned-json", http.MethodPut, "s3.local", "/bucket/unsigned.json", "application/json",
		recAWSJSON, `{"ujson":"ok"}`, recAt)
	mAWSUnsignedJSON.Spec.HTTPReq.Header["Content-Encoding"] = "aws-chunked"
	mAWSUnsignedJSON.Spec.HTTPReq.Header["X-Amz-Content-Sha256"] = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"

	recCSVPayload := "ts,val\n2026-12-24T12:00:00Z,100\n"
	recAWSCSV := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:cccc==\r\n\r\n", len(recCSVPayload), recCSVPayload)
	mAWSUnsignedCSV := makeDynHTTPMock("s3-unsigned-csv", http.MethodPut, "s3.local", "/bucket/unsigned.csv", "text/csv",
		recAWSCSV, `{"ucsv":"ok"}`, recAt)
	mAWSUnsignedCSV.Spec.HTTPReq.Header["Content-Encoding"] = "aws-chunked"

	mBadJSON := makeDynHTTPMock("unparseable-json", http.MethodPost, "api.local", "/v1/raw-json", "application/json",
		`{not-valid-json-1}`, `{"raw":"ok"}`, recAt)

	// 5. Multipart with differing Content-Length / Content-MD5 / Digest part headers.
	buildPDFUpload := func(boundary, orderID, fileName string, pdfBytes []byte, md5Val string) (string, string) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.SetBoundary(boundary)
		h1 := make(textproto.MIMEHeader)
		h1.Set("Content-Disposition", `form-data; name="orderId"`)
		h1.Set("Content-Length", fmt.Sprintf("%d", len(orderID)))
		p1, _ := w.CreatePart(h1)
		_, _ = p1.Write([]byte(orderID))
		h2 := make(textproto.MIMEHeader)
		h2.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
		h2.Set("Content-Type", "application/pdf")
		h2.Set("Content-Length", fmt.Sprintf("%d", len(pdfBytes)))
		h2.Set("Content-MD5", md5Val)
		h2.Set("Digest", "sha-256="+md5Val)
		h2.Set("Content-Transfer-Encoding", "binary")
		p2, _ := w.CreatePart(h2)
		_, _ = p2.Write(pdfBytes)
		_ = w.Close()
		return "multipart/form-data; boundary=" + boundary, buf.String()
	}
	pdfRecCT, pdfRecBody := buildPDFUpload("pdf-rec", recU, "invoice-"+recU+".pdf", []byte("%PDF-1.4\x00rec-pdf-bytes"), "md5old==")
	pdfLiveCT, pdfLiveBody := buildPDFUpload("pdf-live", liveU, "invoice-"+liveU+".pdf", []byte("%PDF-1.4\x00live-pdf-bytes-longer"), "md5new==")
	mPDFUpload := makeDynHTTPMock("pdf-cl-mp", http.MethodPost, "files.local", "/v1/invoices", pdfRecCT, pdfRecBody, `{"pdf":"ok"}`, recAt)

	// 6. Plain sig query param + body URL with unchanged sig.
	mPartnerSig := makeDynHTTPMock("partner-sig", http.MethodGet, "partner.local",
		"/v1/listings?apikey=K&ts=1766577600&sig=0123456789abcdef0123456789abcdef", "", "", `{"list":"ok"}`, recAt)
	mBodySig := makeDynHTTPMock("body-url-sig", http.MethodPost, "mail.local", "/v1/signed-link", "application/json",
		`{"link":"https://app.example.com/u/`+recU+`?sig=abcdef0123456789abcdef0123456789"}`, `{"bsig":"ok"}`, recAt)

	// 7. XML with ISO-8859-1, HTML entity &nbsp;, and XML 1.1 fallback.
	mXMLIso := makeDynHTTPMock("xml-iso", http.MethodPost, "pay.local", "/v1/soap-iso", "application/xml",
		`<?xml version="1.0" encoding="ISO-8859-1"?><Payment><MsgId>`+recU+`</MsgId><Amount>100</Amount><Label>ok&nbsp;1</Label></Payment>`, `{"iso":"ok"}`, recAt)
	mXML11 := makeDynHTTPMock("xml-11", http.MethodPost, "pay.local", "/v1/soap-11", "application/xml",
		`<?xml version="1.1" encoding="windows-1252"?><Payment><MsgId>`+recU+`</MsgId></Payment>`, `{"x11":"ok"}`, recAt)

	// 8. Echo: single-pass (no 23->24->25 chain) + valid JSON escaping.
	mEchoChain := makeDynHTTPMock("echo-no-chain", http.MethodPost, "api.local", "/v1/echo-chain", "application/json",
		`{"a":"Week of 23 December 2026","b":"Week of 24 December 2026"}`,
		`{"first":"Week of 23 December 2026","second":"Week of 24 December 2026"}`, recAt)
	mEchoEscape := makeDynHTTPMock("echo-json-escape", http.MethodPost, "api.local", "/v1/echo-esc", "application/json",
		`{"note":"note-rec-initial-001"}`, `{"echoed":"note-rec-initial-001"}`, recAt)

	// 9. Form body: unparseable ';' + dynamic map key items[<uuid>].
	mFormSemi := makeDynHTTPMock("form-semi", http.MethodPost, "api.local", "/v1/form-semi", "application/x-www-form-urlencoded",
		"a=1;b="+recU, `{"semi":"ok"}`, recAt)
	mFormDynKey := makeDynHTTPMock("form-dynkey", http.MethodPost, "api.local", "/v1/form-dynkey", "application/x-www-form-urlencoded",
		"alpha=one&items["+recU+"]=2", `{"dkey":"ok"}`, recAt)

	mm := stageFilledDynamicMM(t, "tc-closed-reasons-values", []*models.Mock{
		mMail, mSMSForm, mMailgun, mProm,
		mCopyDyn, mCopyStatic,
		mFrag, mSlack, mUserDyn, mUserStatic,
		mAWSUnsignedJSON, mAWSUnsignedCSV, mBadJSON,
		mPDFUpload,
		mPartnerSig, mBodySig,
		mXMLIso, mXML11,
		mEchoChain, mEchoEscape,
		mFormSemi, mFormDynKey,
	}, recAt)

	// Verify unclear whole-text serving (mail, SMS, multipart text, Prometheus):
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mail.local", "/v1/sendgrid", "application/json",
		`{"html":"<p>Order of 25 December 2026</p><a href=\"https://app.example.com/orders/`+liveU+`\">view</a>"}`, nil)); st != http.StatusOK || b != `{"mail":"ok"}` {
		t.Fatalf("SendGrid HTML mail with date+link must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "sms.local", "/v1/messages", "application/x-www-form-urlencoded",
		"To=%2B15550100&Body=Your+code+is+739104+or+open+https%3A%2F%2Fapp.example.com%2Fverify%3Ftoken%3D"+liveU, nil)); st != http.StatusOK || b != `{"sms":"ok"}` {
		t.Fatalf("Twilio SMS form with OTP+link must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mg.local", "/v3/messages", "multipart/form-data; boundary=mg-live",
		liveMG.String(), nil)); st != http.StatusOK || b != `{"mg":"ok"}` {
		t.Fatalf("Mailgun multipart OTP text must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "prom.local", "/metrics/job/batch", "text/plain",
		"job_duration_seconds 3.61\n", nil)); st != http.StatusOK || b != `{"prom":"ok"}` {
		t.Fatalf("Prometheus text/plain gauge must be served: status=%d body=%q", st, b)
	}

	// Verify X-Amz-Copy-Source dynamic key vs static key refusal:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/final/"+liveU+".pdf", "", "",
		map[string]string{"X-Amz-Copy-Source": "bucket/tmp/" + liveU + ".pdf?versionId=v1-" + liveU})); st != http.StatusOK || b != `{"etag":"`+liveU+`"}` {
		t.Fatalf("S3 CopyObject with fresh UUID in X-Amz-Copy-Source must be served & echoed: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/fixed", "", "",
		map[string]string{"X-Amz-Copy-Source": "/bucket/b"})); st == http.StatusOK {
		t.Fatalf("S3 CopyObject static key /bucket/a -> /bucket/b must be refused, got 200")
	}

	// Verify URL fragments, multiline Slack message, and userinfo:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mail.local", "/v1/reset", "application/json",
		`{"reset_url":"https://app.example.com/#/reset?token=`+liveU+`"}`, nil)); st != http.StatusOK || b != `{"frag":"ok"}` {
		t.Fatalf("hash-routed URL fragment with fresh token must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/slack", "application/json",
		`{"text":"https://ci.example.com/builds/`+liveU+`\nBuild passed"}`, nil)); st != http.StatusOK || b != `{"slack":"ok"}` {
		t.Fatalf("multiline Slack URL message must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/url-user-dyn", "application/json",
		`{"url":"https://`+liveU+`@api.example.com/v1/hook"}`, nil)); st != http.StatusOK || b != `{"udyn":"ok"}` {
		t.Fatalf("body URL with dynamic UUID userinfo must be served: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/url-user-static", "application/json",
		`{"url":"https://bob@api.example.com/v1/hook"}`, nil)); st == http.StatusOK {
		t.Fatalf("body URL with static userinfo alice -> bob must be refused, got 200")
	}

	// Verify unsigned-trailer aws-chunked JSON/CSV and unparseable JSON:
	liveJSONPayload := fmt.Sprintf(`{"id":%q,"at":"2026-12-25T12:00:00Z"}`, liveU)
	liveAWSJSON := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:bbbb==\r\n\r\n", len(liveJSONPayload), liveJSONPayload)
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/unsigned.json", "application/json",
		liveAWSJSON, map[string]string{"Content-Encoding": "aws-chunked", "X-Amz-Content-Sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER"})); st != http.StatusOK || b != `{"ujson":"ok"}` {
		t.Fatalf("unsigned-trailer aws-chunked JSON upload must be served: status=%d body=%q", st, b)
	}
	liveCSVPayload := "ts,val\n2026-12-25T12:00:00Z,100\n"
	liveAWSCSV := fmt.Sprintf("%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:dddd==\r\n\r\n", len(liveCSVPayload), liveCSVPayload)
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/unsigned.csv", "text/csv",
		liveAWSCSV, map[string]string{"Content-Encoding": "aws-chunked"})); st != http.StatusOK || b != `{"ucsv":"ok"}` {
		t.Fatalf("unsigned-trailer aws-chunked CSV upload must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/raw-json", "application/json",
		`{not-valid-json-2}`, nil)); st != http.StatusOK || b != `{"raw":"ok"}` {
		t.Fatalf("unparseable JSON on both sides must be served as Unclear: status=%d body=%q", st, b)
	}

	// Verify multipart part Content-Length/MD5/Digest tolerance:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "files.local", "/v1/invoices", pdfLiveCT, pdfLiveBody, nil)); st != http.StatusOK || b != `{"pdf":"ok"}` {
		t.Fatalf("multipart PDF upload with differing part Content-Length/MD5/Digest must be served: status=%d body=%q", st, b)
	}

	// Verify plain sig query param and unchanged body-URL sig:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "partner.local",
		"/v1/listings?apikey=K&ts=1766664000&sig=fedcba9876543210fedcba9876543210", "", "", nil)); st != http.StatusOK || b != `{"list":"ok"}` {
		t.Fatalf("partner API plain sig query param must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mail.local", "/v1/signed-link", "application/json",
		`{"link":"https://app.example.com/u/`+liveU+`?sig=abcdef0123456789abcdef0123456789"}`, nil)); st != http.StatusOK || b != `{"bsig":"ok"}` {
		t.Fatalf("body URL with unchanged sig and fresh UUID path must be served: status=%d body=%q", st, b)
	}

	// Verify XML declared encodings, HTML entities, and XML 1.1 fallback:
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "pay.local", "/v1/soap-iso", "application/xml",
		`<?xml version="1.0" encoding="ISO-8859-1"?><Payment><MsgId>`+liveU+`</MsgId><Amount>999</Amount><Label>ok&nbsp;1</Label></Payment>`, nil)); st == http.StatusOK {
		t.Fatalf("ISO-8859-1 XML with changed business Amount must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "pay.local", "/v1/soap-iso", "application/xml",
		`<?xml version="1.0" encoding="ISO-8859-1"?><Payment><MsgId>`+liveU+`</MsgId><Amount>100</Amount><Label>ok&nbsp;1</Label></Payment>`, nil)); st != http.StatusOK || b != `{"iso":"ok"}` {
		t.Fatalf("ISO-8859-1 XML with HTML entity and fresh MsgId must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "pay.local", "/v1/soap-11", "application/xml",
		`<?xml version="1.1" encoding="windows-1252"?><Payment><MsgId>`+liveU+`</MsgId></Payment>`, nil)); st != http.StatusOK || b != `{"x11":"ok"}` {
		t.Fatalf("XML 1.1 unparseable fallback must be served as Unclear: status=%d body=%q", st, b)
	}

	// Verify Echo single-pass (no chain) + JSON escaping:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/echo-chain", "application/json",
		`{"a":"Week of 24 December 2026","b":"Week of 25 December 2026"}`, nil)); st != http.StatusOK ||
		b != `{"first":"Week of 24 December 2026","second":"Week of 25 December 2026"}` {
		t.Fatalf("single-pass echo must not chain 23->24->25: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/echo-esc", "application/json",
		`{"note":"line1\n\"quoted\"\\slash"}`, nil)); st != http.StatusOK || !json.Valid([]byte(b)) {
		t.Fatalf("echo with quotes/backslash/newline must keep response valid JSON: status=%d body=%q", st, b)
	}

	// Verify Form unparseable ';' + dynamic map key:
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/form-semi", "application/x-www-form-urlencoded",
		"a=1;b="+liveU, nil)); st != http.StatusOK || b != `{"semi":"ok"}` {
		t.Fatalf("unparseable form with ';' must be served as Unclear: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/form-dynkey", "application/x-www-form-urlencoded",
		"alpha=one&items["+liveU+"]=2", nil)); st != http.StatusOK || b != `{"dkey":"ok"}` {
		t.Fatalf("form with dynamic key items[<uuid>] must be served: status=%d body=%q", st, b)
	}

	// Verify work-budget limit: 80 shuffled all-dynamic UUIDs (>4096 pairs):
	// equal over limit = served without notice; proven diff before limit = refused;
	// fresh shuffled over limit = served with notice.
	buildDynList := func(seed int, currency string, reverse bool) string {
		ids := make([]string, 80)
		for i := 0; i < 80; i++ {
			idx := i
			if reverse {
				idx = 79 - i
			}
			ids[i] = fmt.Sprintf("00000000-0000-4000-8000-%012x", seed+idx)
		}
		b, _ := json.Marshal(map[string]any{"currency": currency, "ids": ids})
		return string(b)
	}
	rec80 := buildDynList(1000, "USD", false)
	m80Eq := makeDynHTTPMock("dyn-80-eq", http.MethodPost, "api.local", "/v1/dyn80", "application/json", rec80, `{"d80":"eq"}`, recAt)
	m80Fresh := makeDynHTTPMock("dyn-80-fresh", http.MethodPost, "api.local", "/v1/dyn80", "application/json", rec80, `{"d80":"fresh"}`, recAt.Add(time.Millisecond))
	mmLim := stageFilledDynamicMM(t, "tc-work-limit-80", []*models.Mock{m80Eq, m80Fresh}, recAt)

	beforeEq := logs.Len()
	if st, b, _ := sendDynamicRawHTTP(t, h, mmLim, makeRawReq(http.MethodPost, "api.local", "/v1/dyn80", "application/json", rec80, nil)); st != http.StatusOK || b != `{"d80":"eq"}` {
		t.Fatalf("equal 80-item dynamic list must be served exact: status=%d body=%q", st, b)
	}
	if logs.Len() != beforeEq {
		t.Fatalf("equal 80-item list must emit 0 notices, got %d", logs.Len()-beforeEq)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmLim, makeRawReq(http.MethodPost, "api.local", "/v1/dyn80", "application/json", buildDynList(2000, "EUR", true), nil)); st == http.StatusOK {
		t.Fatalf("proven currency diff before 80-item array budget limit must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmLim, makeRawReq(http.MethodPost, "api.local", "/v1/dyn80", "application/json", buildDynList(2000, "USD", true), nil)); st != http.StatusOK || b != `{"d80":"fresh"}` {
		t.Fatalf("fresh shuffled 80-item list over pair budget must be served with notice: status=%d body=%q", st, b)
	}
}

// TestStrictHTTP_SelectionDoorOrderRepeatAndStartupEqual verifies the door
// order through the real MockManager (ServeExactWorker + ServeExactTest):
//  1. Recorded d1, d2 once each; GET d1, d1, d2 (path and query, sequential
//     and parallel) -> answers 1, 1, 2 (d2 never stolen by repeat of d1).
//  2. Recorded POST d1, d2 once each; POST d1, d1, d2 -> call 1 gets 1,
//     call 2 is refused (502), and call 3 gets 2.
//  3. Start-up recording equal to the live call + own look-alike (date, UUID,
//     DynamoDB POST key), both with own unused and own already answered ->
//     serves the start-up answer and keeps the own recording unused.
func TestStrictHTTP_SelectionDoorOrderRepeatAndStartupEqual(t *testing.T) {
	h := httpint.New(zap.NewNop())
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("get_repeat_before_lookalike_path_and_query_seq_and_parallel", func(t *testing.T) {
		for _, mode := range []string{"path", "query"} {
			t.Run(mode, func(t *testing.T) {
				u1, u2 := "/rates/2026-11-24", "/rates/2026-11-25"
				if mode == "query" {
					u1, u2 = "/rates?date=2026-11-24", "/rates?date=2026-11-25"
				}
				// Sequential: d1, d1, d2 -> 1, 1, 2.
				m1 := makeDynHTTPMock("rate-1", http.MethodGet, "fx.local", u1, "", "", `{"rate":1}`, recAt)
				m2 := makeDynHTTPMock("rate-2", http.MethodGet, "fx.local", u2, "", "", `{"rate":2}`, recAt.Add(time.Millisecond))
				mm := stageFilledDynamicMM(t, "tc-repeat-seq-"+mode, []*models.Mock{m1, m2}, recAt)

				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "fx.local", u1, "", "", nil)); st != http.StatusOK || b != `{"rate":1}` {
					t.Fatalf("call 1 (d1): status=%d body=%q", st, b)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "fx.local", u1, "", "", nil)); st != http.StatusOK || b != `{"rate":1}` {
					t.Fatalf("call 2 (repeat d1) must get answer 1, not steal d2: status=%d body=%q", st, b)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "fx.local", u2, "", "", nil)); st != http.StatusOK || b != `{"rate":2}` {
					t.Fatalf("call 3 (d2) must get answer 2: status=%d body=%q", st, b)
				}

				// Parallel: d1, d1, d2 concurrently -> answers {1, 1, 2}.
				mp1 := makeDynHTTPMock("rate-p1", http.MethodGet, "fx.local", u1, "", "", `{"rate":1}`, recAt)
				mp2 := makeDynHTTPMock("rate-p2", http.MethodGet, "fx.local", u2, "", "", `{"rate":2}`, recAt.Add(time.Millisecond))
				mmP := stageFilledDynamicMM(t, "tc-repeat-par-"+mode, []*models.Mock{mp1, mp2}, recAt)
				// Warm first d1 call, then race repeat d1 + d2 concurrently.
				if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodGet, "fx.local", u1, "", "", nil)); st != http.StatusOK || b != `{"rate":1}` {
					t.Fatalf("parallel warm d1: status=%d body=%q", st, b)
				}
				var wg sync.WaitGroup
				var sA, sB int
				var bA, bB string
				wg.Add(2)
				go func() {
					defer wg.Done()
					sA, bA, _ = sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodGet, "fx.local", u1, "", "", nil))
				}()
				go func() {
					defer wg.Done()
					sB, bB, _ = sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodGet, "fx.local", u2, "", "", nil))
				}()
				wg.Wait()
				if sA != http.StatusOK || bA != `{"rate":1}` {
					t.Fatalf("parallel repeat d1: status=%d body=%q, want 200 rate:1", sA, bA)
				}
				if sB != http.StatusOK || bB != `{"rate":2}` {
					t.Fatalf("parallel d2: status=%d body=%q, want 200 rate:2", sB, bB)
				}
			})
		}
	})

	t.Run("post_repeat_refused_and_lookalike_stays_unspent", func(t *testing.T) {
		m1 := makeDynHTTPMock("post-d1", http.MethodPost, "fx.local", "/search", "application/json", `{"date":"2026-11-24"}`, `{"res":1}`, recAt)
		m2 := makeDynHTTPMock("post-d2", http.MethodPost, "fx.local", "/search", "application/json", `{"date":"2026-11-25"}`, `{"res":2}`, recAt.Add(time.Millisecond))
		mm := stageFilledDynamicMM(t, "tc-repeat-post", []*models.Mock{m1, m2}, recAt)

		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "fx.local", "/search", "application/json", `{"date":"2026-11-24"}`, nil)); st != http.StatusOK || b != `{"res":1}` {
			t.Fatalf("POST call 1 (d1): status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "fx.local", "/search", "application/json", `{"date":"2026-11-24"}`, nil)); st == http.StatusOK {
			t.Fatalf("POST call 2 (repeat d1) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "fx.local", "/search", "application/json", `{"date":"2026-11-25"}`, nil)); st != http.StatusOK || b != `{"res":2}` {
			t.Fatalf("POST call 3 (d2) must still get answer 2: status=%d body=%q", st, b)
		}
	})

	t.Run("startup_equal_beats_own_lookalike_unused_and_answered", func(t *testing.T) {
		const uuidA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		const uuidB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		type startupCase struct {
			name     string
			method   string
			urlA     string
			urlB     string
			ct       string
			bodyA    string
			bodyB    string
			seedResp string
		}
		cases := []startupCase{
			{
				name:   "date_query",
				method: http.MethodGet,
				urlA:   "/rates?date=2026-11-24",
				urlB:   "/rates?date=2026-11-25",
			},
			{
				name:     "server_uuid",
				method:   http.MethodGet,
				urlA:     "/v1/settings?tenant=" + uuidA,
				urlB:     "/v1/settings?tenant=" + uuidB,
				seedResp: `{"tenants":[` + fmt.Sprintf("%q,%q", uuidA, uuidB) + `]}`,
			},
			{
				name:   "dynamodb_getitem_post",
				method: http.MethodPost,
				urlA:   "/",
				urlB:   "/",
				ct:     "application/json",
				bodyA:  `{"TableName":"cfg","Key":{"pk":{"S":"2026-11-24"}}}`,
				bodyB:  `{"TableName":"cfg","Key":{"pk":{"S":"2026-11-25"}}}`,
			},
		}
		for _, tc := range cases {
			for _, ownAnsweredFirst := range []bool{false, true} {
				subName := tc.name + "_unused"
				if ownAnsweredFirst {
					subName = tc.name + "_answered"
				}
				t.Run(subName, func(t *testing.T) {
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mStartup := makeDynHTTPMock("startup-eq", tc.method, "svc.local", tc.urlA, tc.ct, tc.bodyA, `{"from":"startup"}`, recAt.Add(-time.Minute))
					mOwn := makeDynHTTPMock("own-lookalike", tc.method, "svc.local", tc.urlB, tc.ct, tc.bodyB, `{"from":"own"}`, recAt)
					var workerMocks []*models.Mock
					var workerNames []string
					if tc.seedResp != "" {
						mSeed := makeDynHTTPMock("seed-uuids", http.MethodGet, "svc.local", "/v1/seed", "", "", tc.seedResp, recAt.Add(-2*time.Minute))
						workerMocks = append(workerMocks, mSeed)
						workerNames = append(workerNames, mSeed.Name)
					}
					workerMocks = append(workerMocks, mStartup)
					workerNames = append(workerNames, mStartup.Name)
					all := append(append([]*models.Mock(nil), workerMocks...), mOwn)
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, m := range all {
							mc := m
							if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
								break
							}
						}
						return nil
					})
					mm.SetMocksWithWindow([]*models.Mock{mOwn}, workerMocks, models.BaseTime, recAt.Add(time.Hour))
					mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-startup-eq-" + subName, Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
					mm.ServeExactWorker(workerNames)
					mm.ServeExactTest("tc-startup-eq-"+subName, []*models.Mock{mOwn})

					if ownAnsweredFirst {
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(tc.method, "svc.local", tc.urlB, tc.ct, tc.bodyB, nil)); st != http.StatusOK || b != `{"from":"own"}` {
							t.Fatalf("own call first: status=%d body=%q", st, b)
						}
					}
					// Refresh matching the start-up recording MUST get the start-up answer!
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(tc.method, "svc.local", tc.urlA, tc.ct, tc.bodyA, nil)); st != http.StatusOK || b != `{"from":"startup"}` {
						t.Fatalf("equal start-up refresh must get startup answer (not own look-alike or 502): status=%d body=%q", st, b)
					}
					if !ownAnsweredFirst {
						// Own look-alike MUST still be unspent and serve its own call!
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(tc.method, "svc.local", tc.urlB, tc.ct, tc.bodyB, nil)); st != http.StatusOK || b != `{"from":"own"}` {
							t.Fatalf("own look-alike must remain unused and answer its own call: status=%d body=%q", st, b)
						}
					}
				})
			}
		}
	})

	t.Run("post_array_two_orders_called_same_order_twice_serves_both", func(t *testing.T) {
		m1 := makeDynHTTPMock("batch-arr-1", http.MethodPost, "users.local", "/v1/batch", "application/json", `{"ids":[1,2,3]}`, `{"batch":1}`, recAt)
		m2 := makeDynHTTPMock("batch-arr-2", http.MethodPost, "users.local", "/v1/batch", "application/json", `{"ids":[3,2,1]}`, `{"batch":2}`, recAt.Add(time.Millisecond))
		mm := stageFilledDynamicMM(t, "tc-batch-arr-orders", []*models.Mock{m1, m2}, recAt)

		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "users.local", "/v1/batch", "application/json", `{"ids":[1,2,3]}`, nil)); st != http.StatusOK || b != `{"batch":1}` {
			t.Fatalf("call 1 [1,2,3]: status=%d body=%q, want 200 batch:1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "users.local", "/v1/batch", "application/json", `{"ids":[1,2,3]}`, nil)); st != http.StatusOK || b != `{"batch":2}` {
			t.Fatalf("call 2 [1,2,3] must use unused reordered recording: status=%d body=%q, want 200 batch:2", st, b)
		}
	})

	t.Run("repeated_equal_write_uses_unused_own_appmade_timestamp_and_refuses_single_or_unclear", func(t *testing.T) {
		// Two writes recorded at :01 and :02, both sent in the same second (:01) -> 1, 2.
		ts1 := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Second)
		ts2 := ts1.Add(time.Second)
		mT1 := makeDynHTTPMock("write-ts-1", http.MethodPost, "events.local", "/v1/events", "application/json",
			fmt.Sprintf(`{"at":%q,"kind":"click"}`, ts1.Format(time.RFC3339)), `{"ev":1}`, ts1)
		mT2 := makeDynHTTPMock("write-ts-2", http.MethodPost, "events.local", "/v1/events", "application/json",
			fmt.Sprintf(`{"at":%q,"kind":"click"}`, ts2.Format(time.RFC3339)), `{"ev":2}`, ts2)
		mmTS := stageFilledDynamicMM(t, "tc-write-ts-pair", []*models.Mock{mT1, mT2}, ts1)

		sameSecondReq := makeRawReq(http.MethodPost, "events.local", "/v1/events", "application/json",
			fmt.Sprintf(`{"at":%q,"kind":"click"}`, ts1.Format(time.RFC3339)), nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmTS, sameSecondReq); st != http.StatusOK || b != `{"ev":1}` {
			t.Fatalf("write call 1 (:01): status=%d body=%q, want 200 ev:1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmTS, sameSecondReq); st != http.StatusOK || b != `{"ev":2}` {
			t.Fatalf("write call 2 (:01) must use unused own :02 recording: status=%d body=%q, want 200 ev:2", st, b)
		}
		// Third write with no unused own recording left must be refused.
		if st, b, _ := sendDynamicRawHTTP(t, h, mmTS, sameSecondReq); st == http.StatusOK {
			t.Fatalf("write call 3 (recorded twice) must be refused, got 200 body=%q", b)
		}

		// Write recorded once and sent twice must be refused on the second call.
		mOnce := makeDynHTTPMock("write-once", http.MethodPost, "events.local", "/v1/once", "application/json", `{"op":"charge","amount":50}`, `{"charged":1}`, recAt)
		mmOnce := stageFilledDynamicMM(t, "tc-write-once", []*models.Mock{mOnce}, recAt)
		onceReq := makeRawReq(http.MethodPost, "events.local", "/v1/once", "application/json", `{"op":"charge","amount":50}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmOnce, onceReq); st != http.StatusOK || b != `{"charged":1}` {
			t.Fatalf("single write call 1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmOnce, onceReq); st == http.StatusOK {
			t.Fatalf("single write call 2 must be refused, got 200 body=%q", b)
		}
	})

	t.Run("secret_masked_login_startup_and_cross_test_reads_served", func(t *testing.T) {
		mStartMasked := makeDynHTTPMock("startup-masked-login", http.MethodGet, "auth.local", "/v1/config", "", "", `{"cfg":"ok"}`, recAt.Add(-time.Minute))
		mStartMasked.Spec.HTTPReq.Header["Authorization"] = "Bearer [REDACTED]"
		mStartMasked.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "header.authorization"}

		mOtherTestMasked := makeDynHTTPMock("other-test-masked-login", http.MethodGet, "auth.local", "/v1/profile", "", "", `{"profile":"ok"}`, recAt.Add(2*time.Second))
		mOtherTestMasked.Spec.HTTPReq.Header["Authorization"] = "Bearer [REDACTED]"
		mOtherTestMasked.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "header.authorization"}

		mOwnHealth := makeDynHTTPMock("own-health", http.MethodGet, "auth.local", "/v1/health", "", "", `{"ok":true}`, recAt.Add(15*time.Second))

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		for _, m := range []*models.Mock{mStartMasked, mOtherTestMasked, mOwnHealth} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-other-masked", Start: recAt, End: recAt.Add(8 * time.Second)},
			{TestCase: "tc-masked-login", Start: recAt.Add(10 * time.Second), End: recAt.Add(20 * time.Second)},
		})
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(map[string]string{
			mOtherTestMasked.Name: "tc-other-masked",
			mOwnHealth.Name:       "tc-masked-login",
		}, []string{"tc-other-masked", "tc-masked-login"}, nil, false)
		mm.SetMocksWithWindow([]*models.Mock{mOwnHealth}, []*models.Mock{mStartMasked}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactWorker([]string{mStartMasked.Name})
		mm.ServeExactTest("tc-masked-login", []*models.Mock{mOwnHealth})

		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "auth.local", "/v1/config", "", "", map[string]string{"Authorization": "Bearer live-secret-token-a"})); st != http.StatusOK || b != `{"cfg":"ok"}` {
			t.Fatalf("secret-masked startup read must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "auth.local", "/v1/profile", "", "", map[string]string{"Authorization": "Bearer live-secret-token-b"})); st != http.StatusOK || b != `{"profile":"ok"}` {
			t.Fatalf("secret-masked read from another test must be served: status=%d body=%q", st, b)
		}

		// Real enterprise secret masking (m.Noise anchored pattern without keployPII):
		// two tests with two different live bearer tokens must both get the startup
		// read, cross-test cold-cache read, and repeat GET cleanly.
		mEntStart := makeDynHTTPMock("ent-startup-masked", http.MethodGet, "ent.local", "/v1/cfg", "", "", `{"ent":"cfg"}`, recAt.Add(-time.Minute))
		mEntStart.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_abc"
		mEntStart.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mEntStart.TestModeInfo.Lifetime = models.LifetimeSession
		mEntStart.TestModeInfo.IsFiltered = false
		mEntStart.Noise = []string{`^REDACTED_abc$`}

		mEntOther := makeDynHTTPMock("ent-other-masked", http.MethodGet, "ent.local", "/v1/account", "", "", `{"ent":"acct"}`, recAt.Add(3*time.Second))
		mEntOther.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_abc"
		mEntOther.Noise = []string{`^REDACTED_abc$`}

		// Two masked logins of one user recorded in test-1 and test-2 (different
		// per-call masked tokens): Unknown is not a second user, so a third test's
		// cross-test cold-cache read must still be served.
		mMeMasked1 := makeDynHTTPMock("me-masked-1", http.MethodGet, "ent.local", "/v1/me", "", "", `{"user":"alice","v":1}`, recAt.Add(4*time.Second))
		mMeMasked1.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_tok1"
		mMeMasked1.Noise = []string{`^REDACTED_tok1$`}
		mMeMasked2 := makeDynHTTPMock("me-masked-2", http.MethodGet, "ent.local", "/v1/me", "", "", `{"user":"alice","v":2}`, recAt.Add(11*time.Second))
		mMeMasked2.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_tok2"
		mMeMasked2.Noise = []string{`^REDACTED_tok2$`}

		mEntOwn1 := makeDynHTTPMock("ent-own-1", http.MethodGet, "ent.local", "/v1/health", "", "", `{"p":1}`, recAt.Add(16*time.Second))
		mEntOwn2 := makeDynHTTPMock("ent-own-2", http.MethodGet, "ent.local", "/v1/ready", "", "", `{"p":2}`, recAt.Add(25*time.Second))

		disk2, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget 2: %v", err)
		}
		t.Cleanup(func() { _ = disk2.Close() })
		for _, m := range []*models.Mock{mEntStart, mEntOther, mMeMasked1, mMeMasked2, mEntOwn1, mEntOwn2} {
			if err := disk2.Add(m); err != nil {
				t.Fatalf("disk2.Add(%s): %v", m.Name, err)
			}
		}
		disk2.Finalize()

		mm2 := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.ResetForReplaySession()
		mm2.ArmSetFence()
		mm2.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-ent-1", Start: recAt, End: recAt.Add(8 * time.Second)},
			{TestCase: "tc-ent-2", Start: recAt.Add(10 * time.Second), End: recAt.Add(14 * time.Second)},
			{TestCase: "tc-ent-3", Start: recAt.Add(15 * time.Second), End: recAt.Add(20 * time.Second)},
			{TestCase: "tc-ent-4", Start: recAt.Add(22 * time.Second), End: recAt.Add(30 * time.Second)},
		})
		mm2.SetColdCacheSource(disk2.RangeKeysMeta)
		mm2.SetColdCacheOwners(map[string]string{
			mEntOther.Name:  "tc-ent-1",
			mMeMasked1.Name: "tc-ent-1",
			mMeMasked2.Name: "tc-ent-2",
			mEntOwn1.Name:   "tc-ent-3",
			mEntOwn2.Name:   "tc-ent-4",
		}, []string{"tc-ent-1", "tc-ent-2", "tc-ent-3", "tc-ent-4"}, nil, false)
		mm2.SetMocksWithWindow([]*models.Mock{mEntOwn1, mEntOwn2}, []*models.Mock{mEntStart}, models.BaseTime, recAt.Add(time.Hour))
		mm2.ServeExactWorker([]string{mEntStart.Name})

		// Test 3 with live-tok-1: startup read + cross-test cold-cache read (including
		// two masked logins of one user from test-1 and test-2) are all served.
		mm2.ServeExactTest("tc-ent-3", []*models.Mock{mEntOwn1})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "ent.local", "/v1/cfg", "", "", map[string]string{"Authorization": "Bearer live-tok-1"})); st != http.StatusOK || b != `{"ent":"cfg"}` {
			t.Fatalf("enterprise secret-masked startup read test 3: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "ent.local", "/v1/account", "", "", map[string]string{"Authorization": "Bearer live-tok-1"})); st != http.StatusOK || b != `{"ent":"acct"}` {
			t.Fatalf("enterprise secret-masked cold-cache read test 3: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "ent.local", "/v1/me", "", "", map[string]string{"Authorization": "Bearer live-tok-1"})); st != http.StatusOK || (b != `{"user":"alice","v":1}` && b != `{"user":"alice","v":2}`) {
			t.Fatalf("two masked logins of one user read from test 3 must be served, got status=%d body=%q", st, b)
		}
		// Test 4 with a different live-tok-2: startup read + repeat GET must NOT be blocked by test 3's token!
		mm2.ServeExactTest("tc-ent-4", []*models.Mock{mEntOwn2})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "ent.local", "/v1/cfg", "", "", map[string]string{"Authorization": "Bearer live-tok-2"})); st != http.StatusOK || b != `{"ent":"cfg"}` {
			t.Fatalf("enterprise secret-masked startup read test 4 (different live token): status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "ent.local", "/v1/cfg", "", "", map[string]string{"Authorization": "Bearer live-tok-2"})); st != http.StatusOK || b != `{"ent":"cfg"}` {
			t.Fatalf("enterprise secret-masked startup repeat GET test 4: status=%d body=%q", st, b)
		}
	})

	t.Run("lookalike_claim_filed_under_live_call_not_recorded_read_and_write", func(t *testing.T) {
		recDay := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -1)
		D := recDay.Format("2006-01-02")
		Dm1 := recDay.AddDate(0, 0, -1).Format("2006-01-02")
		Dp1 := recDay.AddDate(0, 0, +1).Format("2006-01-02")

		// Read: recorded [D->1, D-1->2], called [D+1, D] -> must return 1, 2 (and repeating D+1 gets 1).
		mG1 := makeDynHTTPMock("day-get-1", http.MethodGet, "fx.local", "/r?d="+D, "", "", `{"day":1}`, recDay)
		mG2 := makeDynHTTPMock("day-get-2", http.MethodGet, "fx.local", "/r?d="+Dm1, "", "", `{"day":2}`, recDay.Add(time.Millisecond))
		mmG := stageFilledDynamicMM(t, "tc-live-repeat-get", []*models.Mock{mG1, mG2}, recDay)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "fx.local", "/r?d="+Dp1, "", "", nil)); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("GET D+1: status=%d body=%q, want 200 day:1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "fx.local", "/r?d="+D, "", "", nil)); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("GET D (must not repeat m1 taken by D+1): status=%d body=%q, want 200 day:2", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "fx.local", "/r?d="+Dp1, "", "", nil)); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("GET D+1 repeat (same live call): status=%d body=%q, want 200 day:1", st, b)
		}

		// Write: recorded [D->1, D-1->2], called [D+1, D] -> must return 1, 2.
		mP1 := makeDynHTTPMock("day-post-1", http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+D+`"}`, `{"day":1}`, recDay)
		mP2 := makeDynHTTPMock("day-post-2", http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+Dm1+`"}`, `{"day":2}`, recDay.Add(time.Millisecond))
		mmP := stageFilledDynamicMM(t, "tc-live-repeat-post", []*models.Mock{mP1, mP2}, recDay)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+Dp1+`"}`, nil)); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("POST D+1: status=%d body=%q, want 200 day:1", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+D+`"}`, nil)); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("POST D (must claim unused m2, not refuse as repeat of m1): status=%d body=%q, want 200 day:2", st, b)
		}

		// Write repeat of SAME live call D+1 must refuse while m2 stays unspent for D.
		mR1 := makeDynHTTPMock("day-post-rep-1", http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+D+`"}`, `{"day":1}`, recDay)
		mR2 := makeDynHTTPMock("day-post-rep-2", http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+Dm1+`"}`, `{"day":2}`, recDay.Add(time.Millisecond))
		mmR := stageFilledDynamicMM(t, "tc-live-repeat-post-same", []*models.Mock{mR1, mR2}, recDay)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmR, makeRawReq(http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+Dp1+`"}`, nil)); st != http.StatusOK || b != `{"day":1}` {
			t.Fatalf("POST D+1 #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmR, makeRawReq(http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+Dp1+`"}`, nil)); st == http.StatusOK {
			t.Fatalf("POST D+1 #2 (same live call) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmR, makeRawReq(http.MethodPost, "fx.local", "/q", "application/json", `{"d":"`+D+`"}`, nil)); st != http.StatusOK || b != `{"day":2}` {
			t.Fatalf("POST D after refused D+1 repeat must still claim m2: status=%d body=%q", st, b)
		}
	})

	t.Run("live_repeat_next_unused_equal_six_rows_read_and_write", func(t *testing.T) {
		const (
			u1 = "11111111-1111-4111-8111-111111111111"
			u2 = "22222222-2222-4222-8222-222222222222"
			v1 = "33333333-3333-4333-8333-333333333333"
			v2 = "44444444-4444-4444-8444-444444444444"
		)

		// (a) Job polling: recorded u,u,u -> 1,2,3; live v,v,v -> 1,2,3; 4th read -> 3; 4th write -> refused.
		mPoll1 := makeDynHTTPMock("poll-1", http.MethodGet, "jobs.local", "/jobs/"+u1, "", "", `{"status":"pending"}`, recAt)
		mPoll2 := makeDynHTTPMock("poll-2", http.MethodGet, "jobs.local", "/jobs/"+u1, "", "", `{"status":"running"}`, recAt.Add(time.Millisecond))
		mPoll3 := makeDynHTTPMock("poll-3", http.MethodGet, "jobs.local", "/jobs/"+u1, "", "", `{"status":"done"}`, recAt.Add(2*time.Millisecond))
		mmPoll := stageFilledDynamicMM(t, "tc-live-repeat-a-get", []*models.Mock{mPoll1, mPoll2, mPoll3}, recAt)
		for i, want := range []string{`{"status":"pending"}`, `{"status":"running"}`, `{"status":"done"}`, `{"status":"done"}`} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmPoll, makeRawReq(http.MethodGet, "jobs.local", "/jobs/"+v1, "", "", nil)); st != http.StatusOK || b != want {
				t.Fatalf("row (a) GET poll #%d: status=%d body=%q, want 200 %s", i+1, st, b, want)
			}
		}
		mWP1 := makeDynHTTPMock("wpoll-1", http.MethodPost, "jobs.local", "/jobs/"+u1+"/ack", "application/json", `{"ok":true}`, `{"n":1}`, recAt)
		mWP2 := makeDynHTTPMock("wpoll-2", http.MethodPost, "jobs.local", "/jobs/"+u1+"/ack", "application/json", `{"ok":true}`, `{"n":2}`, recAt.Add(time.Millisecond))
		mWP3 := makeDynHTTPMock("wpoll-3", http.MethodPost, "jobs.local", "/jobs/"+u1+"/ack", "application/json", `{"ok":true}`, `{"n":3}`, recAt.Add(2*time.Millisecond))
		mmWP := stageFilledDynamicMM(t, "tc-live-repeat-a-post", []*models.Mock{mWP1, mWP2, mWP3}, recAt)
		for i, want := range []string{`{"n":1}`, `{"n":2}`, `{"n":3}`} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmWP, makeRawReq(http.MethodPost, "jobs.local", "/jobs/"+v1+"/ack", "application/json", `{"ok":true}`, nil)); st != http.StatusOK || b != want {
				t.Fatalf("row (a) POST #%d: status=%d body=%q, want 200 %s", i+1, st, b, want)
			}
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmWP, makeRawReq(http.MethodPost, "jobs.local", "/jobs/"+v1+"/ack", "application/json", `{"ok":true}`, nil)); st == http.StatusOK {
			t.Fatalf("row (a) 4th POST must be refused, got 200 body=%q", b)
		}

		// (b) Interleaved u,w,u -> 1,2,3; live v,x,v -> 1,2,3 (read & write).
		mIU1 := makeDynHTTPMock("iu-1", http.MethodGet, "jobs.local", "/jobs/"+u1, "", "", `{"seq":1}`, recAt)
		mIW := makeDynHTTPMock("iw-2", http.MethodGet, "jobs.local", "/jobs/"+u2, "", "", `{"seq":2}`, recAt.Add(time.Millisecond))
		mIU3 := makeDynHTTPMock("iu-3", http.MethodGet, "jobs.local", "/jobs/"+u1, "", "", `{"seq":3}`, recAt.Add(2*time.Millisecond))
		mmInt := stageFilledDynamicMM(t, "tc-live-repeat-b-get", []*models.Mock{mIU1, mIW, mIU3}, recAt)
		for i, pair := range [][2]string{{v1, `{"seq":1}`}, {v2, `{"seq":2}`}, {v1, `{"seq":3}`}} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmInt, makeRawReq(http.MethodGet, "jobs.local", "/jobs/"+pair[0], "", "", nil)); st != http.StatusOK || b != pair[1] {
				t.Fatalf("row (b) GET #%d: status=%d body=%q, want 200 %s", i+1, st, b, pair[1])
			}
		}
		mPU1 := makeDynHTTPMock("pu-1", http.MethodPost, "jobs.local", "/jobs/"+u1, "application/json", `{"step":1}`, `{"seq":1}`, recAt)
		mPW := makeDynHTTPMock("pw-2", http.MethodPost, "jobs.local", "/jobs/"+u2, "application/json", `{"step":1}`, `{"seq":2}`, recAt.Add(time.Millisecond))
		mPU3 := makeDynHTTPMock("pu-3", http.MethodPost, "jobs.local", "/jobs/"+u1, "application/json", `{"step":1}`, `{"seq":3}`, recAt.Add(2*time.Millisecond))
		mmPInt := stageFilledDynamicMM(t, "tc-live-repeat-b-post", []*models.Mock{mPU1, mPW, mPU3}, recAt)
		for i, pair := range [][2]string{{v1, `{"seq":1}`}, {v2, `{"seq":2}`}, {v1, `{"seq":3}`}} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmPInt, makeRawReq(http.MethodPost, "jobs.local", "/jobs/"+pair[0], "application/json", `{"step":1}`, nil)); st != http.StatusOK || b != pair[1] {
				t.Fatalf("row (b) POST #%d: status=%d body=%q, want 200 %s", i+1, st, b, pair[1])
			}
		}

		// (c) Recorded D, D-1 -> 1, 2; live D+1, D+1, D -> 1, 1, 2 for reads.
		recDay := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -1)
		D := recDay.Format("2006-01-02")
		Dm1 := recDay.AddDate(0, 0, -1).Format("2006-01-02")
		Dp1 := recDay.AddDate(0, 0, +1).Format("2006-01-02")
		mC1 := makeDynHTTPMock("c-d1", http.MethodGet, "fx.local", "/rates?d="+D, "", "", `{"r":1}`, recDay)
		mC2 := makeDynHTTPMock("c-d2", http.MethodGet, "fx.local", "/rates?d="+Dm1, "", "", `{"r":2}`, recDay.Add(time.Millisecond))
		mmC := stageFilledDynamicMM(t, "tc-live-repeat-c", []*models.Mock{mC1, mC2}, recDay)
		for i, pair := range [][2]string{{Dp1, `{"r":1}`}, {Dp1, `{"r":1}`}, {D, `{"r":2}`}} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmC, makeRawReq(http.MethodGet, "fx.local", "/rates?d="+pair[0], "", "", nil)); st != http.StatusOK || b != pair[1] {
				t.Fatalf("row (c) GET #%d: status=%d body=%q, want 200 %s", i+1, st, b, pair[1])
			}
		}

		// (d) Two byte ranges of one fresh file (Range header in repeat key).
		mRng1 := makeDynHTTPMock("rng-1", http.MethodGet, "s3.local", "/files/"+u1+".csv", "", "", `part-1-bytes`, recAt)
		mRng1.Spec.HTTPReq.Header["Range"] = "bytes=0-100"
		mRng2 := makeDynHTTPMock("rng-2", http.MethodGet, "s3.local", "/files/"+u1+".csv", "", "", `part-2-bytes`, recAt.Add(time.Millisecond))
		mRng2.Spec.HTTPReq.Header["Range"] = "bytes=101-200"
		mmRng := stageFilledDynamicMM(t, "tc-live-repeat-d-range", []*models.Mock{mRng1, mRng2}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRng, makeRawReq(http.MethodGet, "s3.local", "/files/"+v1+".csv", "", "", map[string]string{"Range": "bytes=0-100"})); st != http.StatusOK || b != `part-1-bytes` {
			t.Fatalf("row (d) Range part 1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRng, makeRawReq(http.MethodGet, "s3.local", "/files/"+v1+".csv", "", "", map[string]string{"Range": "bytes=101-200"})); st != http.StatusOK || b != `part-2-bytes` {
			t.Fatalf("row (d) Range part 2: status=%d body=%q", st, b)
		}

		// (e) Two users on one fresh URL (Authorization header in repeat key).
		mUsrA := makeDynHTTPMock("usr-a", http.MethodGet, "orders.local", "/orders/"+u1, "", "", `{"allowed":true}`, recAt)
		mUsrA.Spec.HTTPReq.Header["Authorization"] = "Bearer token-alice"
		mUsrB := makeDynHTTPMock("usr-b", http.MethodGet, "orders.local", "/orders/"+u1, "", "", `{"error":"forbidden"}`, recAt.Add(time.Millisecond))
		mUsrB.Spec.HTTPReq.Header["Authorization"] = "Bearer token-bob"
		mUsrB.Spec.HTTPResp.StatusCode = http.StatusForbidden
		mmUsr := stageFilledDynamicMM(t, "tc-live-repeat-e-users", []*models.Mock{mUsrA, mUsrB}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmUsr, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": "Bearer token-alice"})); st != http.StatusOK || b != `{"allowed":true}` {
			t.Fatalf("row (e) user A: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmUsr, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": "Bearer token-bob"})); st != http.StatusForbidden || b != `{"error":"forbidden"}` {
			t.Fatalf("row (e) user B must get 403, not user A's 200: status=%d body=%q", st, b)
		}

		// (f) Same webhook recorded twice with unclear field ("1ms"), sent twice ("2ms") -> both served; 3rd refused.
		mWh1 := makeDynHTTPMock("wh-1", http.MethodPost, "hooks.local", "/v1/job-hook", "application/json", `{"event":"done","took":"1ms"}`, `{"hook":1}`, recAt)
		mWh2 := makeDynHTTPMock("wh-2", http.MethodPost, "hooks.local", "/v1/job-hook", "application/json", `{"event":"done","took":"1ms"}`, `{"hook":2}`, recAt.Add(time.Millisecond))
		mmWh := stageFilledDynamicMM(t, "tc-live-repeat-f-webhook", []*models.Mock{mWh1, mWh2}, recAt)
		whReq := makeRawReq(http.MethodPost, "hooks.local", "/v1/job-hook", "application/json", `{"event":"done","took":"2ms"}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmWh, whReq); st != http.StatusOK || b != `{"hook":1}` {
			t.Fatalf("row (f) webhook #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmWh, whReq); st != http.StatusOK || b != `{"hook":2}` {
			t.Fatalf("row (f) webhook #2 must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmWh, whReq); st == http.StatusOK {
			t.Fatalf("row (f) webhook #3 (only 2 recorded) must be refused, got 200 body=%q", b)
		}

		// Stable caller identity (authid) on signed/per-call Authorization headers,
		// both unmasked and with secret masking enabled, plus single-use GET message
		// delivery and Azure user-delegation SAS timestamps.
		const (
			sigV4Rec1  = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			sigV4Rec2  = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			sigV4Live1 = "AWS4-HMAC-SHA256 Credential=AKIAOTHERKEY12345678/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
			sigV4Put   = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
			sigV4PutL  = "AWS4-HMAC-SHA256 Credential=AKIAOTHERKEY12345678/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
			sigV4SQS1  = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=1111111111111111111111111111111111111111111111111111111111111111"
			sigV4SQS2  = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=2222222222222222222222222222222222222222222222222222222222222222"
			sigV4SQSL  = "AWS4-HMAC-SHA256 Credential=AKIAOTHERKEY12345678/20261225/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=3333333333333333333333333333333333333333333333333333333333333333"
		)

		// 1) AWS SigV4 HEAD (404) -> PUT (200) -> HEAD (200) with two signatures (rotating both recorded and live).
		const (
			sigV4Live2 = "AWS4-HMAC-SHA256 Credential=AKIAOTHERKEY12345678/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			sigV4SQSL2 = "AWS4-HMAC-SHA256 Credential=AKIAOTHERKEY12345678/20261225/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=4444444444444444444444444444444444444444444444444444444444444444"
		)
		mS3Head1 := makeDynHTTPMock("s3-head-1", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "", "", "", recAt)
		mS3Head1.Spec.HTTPReq.Header["Authorization"] = sigV4Rec1
		mS3Head1.Spec.HTTPReq.Header["X-Amz-Date"] = "20261224T100001Z"
		mS3Head1.Spec.HTTPResp.StatusCode = http.StatusNotFound
		mS3Put := makeDynHTTPMock("s3-put", http.MethodPut, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "text/csv", "a,b\n1,2\n", "", recAt.Add(time.Second))
		mS3Put.Spec.HTTPReq.Header["Authorization"] = sigV4Put
		mS3Put.Spec.HTTPReq.Header["X-Amz-Date"] = "20261224T100002Z"
		mS3Head2 := makeDynHTTPMock("s3-head-2", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "", "", "", recAt.Add(2*time.Second))
		mS3Head2.Spec.HTTPReq.Header["Authorization"] = sigV4Rec2
		mS3Head2.Spec.HTTPReq.Header["X-Amz-Date"] = "20261224T100003Z"
		mS3Head2.Spec.HTTPReq.Header["X-Amz-Security-Token"] = "sts-session-token-1"
		mS3Head2.Spec.HTTPResp.StatusCode = http.StatusOK
		mmS3 := stageFilledDynamicMM(t, "tc-live-repeat-sigv4-head", []*models.Mock{mS3Head1, mS3Put, mS3Head2}, recAt)
		if st, _, _ := sendDynamicRawHTTP(t, h, mmS3, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "", "", map[string]string{"Authorization": sigV4Live1, "X-Amz-Date": "20261225T100001Z"})); st != http.StatusNotFound {
			t.Fatalf("SigV4 HEAD #1: status=%d, want 404", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmS3, makeRawReq(http.MethodPut, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "text/csv", "a,b\n1,2\n", map[string]string{"Authorization": sigV4PutL, "X-Amz-Date": "20261225T100001Z"})); st != http.StatusOK {
			t.Fatalf("SigV4 PUT: status=%d, want 200", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmS3, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "", "", map[string]string{"Authorization": sigV4Live2, "X-Amz-Date": "20261225T100002Z", "X-Amz-Security-Token": "sts-live-2"})); st != http.StatusOK {
			t.Fatalf("SigV4 HEAD #2 after PUT must advance to unused 200 recording, got status=%d", st)
		}

		// 2) AWS SigV4 SQS send_message twice with two signatures and unclear took field.
		mSQS1 := makeDynHTTPMock("sqs-1", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"1ms"}`, `{"msg":1}`, recAt)
		mSQS1.Spec.HTTPReq.Header["Authorization"] = sigV4SQS1
		mSQS1.Spec.HTTPReq.Header["X-Amz-Date"] = "20261224T100001Z"
		mSQS2 := makeDynHTTPMock("sqs-2", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"1ms"}`, `{"msg":2}`, recAt.Add(2*time.Second))
		mSQS2.Spec.HTTPReq.Header["Authorization"] = sigV4SQS2
		mSQS2.Spec.HTTPReq.Header["X-Amz-Date"] = "20261224T100003Z"
		mmSQS := stageFilledDynamicMM(t, "tc-live-repeat-sigv4-sqs", []*models.Mock{mSQS1, mSQS2}, recAt)
		sqsLiveReq := makeRawReq(http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"2ms"}`, map[string]string{"Authorization": sigV4SQSL, "X-Amz-Date": "20261225T100001Z"})
		sqsLiveReq2 := makeRawReq(http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"2ms"}`, map[string]string{"Authorization": sigV4SQSL2, "X-Amz-Date": "20261225T100002Z"})
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSQS, sqsLiveReq); st != http.StatusOK || b != `{"msg":1}` {
			t.Fatalf("SigV4 SQS #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSQS, sqsLiveReq2); st != http.StatusOK || b != `{"msg":2}` {
			t.Fatalf("SigV4 SQS #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSQS, sqsLiveReq2); st == http.StatusOK {
			t.Fatalf("SigV4 SQS #3 (only 2 recorded) must be refused, got 200 body=%q", b)
		}

		// 3) Two JWTs of one user = 1, 2; two JWTs of two users = each its own (read & write).
		jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		makeJWT := func(claims, sig string) string {
			return jwtHdr + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + base64.RawURLEncoding.EncodeToString([]byte(sig))
		}
		jwtAliceRec1 := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"alice","tid":"t1","iat":1766570401,"jti":"r1"}`, "signature-rec-alice-0001")
		jwtAliceRec2 := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"alice","tid":"t1","iat":1766570402,"jti":"r2"}`, "signature-rec-alice-0002")
		jwtBobRec := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"bob","tid":"t1","iat":1766570403,"jti":"r3"}`, "signature-rec-bob-0003")
		jwtAliceLive1 := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"alice","tid":"t1","iat":1766656801,"jti":"l1"}`, "signature-live-alice-001")
		jwtAliceLive2 := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"alice","tid":"t1","iat":1766656802,"jti":"l2"}`, "signature-live-alice-002")
		jwtBobLive := "Bearer " + makeJWT(`{"iss":"https://auth.local","aud":"svc","sub":"bob","tid":"t1","iat":1766656801,"jti":"l3"}`, "signature-live-bob-0003")

		mJWT1 := makeDynHTTPMock("jwt-a1", http.MethodGet, "svc.local", "/jobs/"+u1, "", "", `{"step":1}`, recAt)
		mJWT1.Spec.HTTPReq.Header["Authorization"] = jwtAliceRec1
		mJWT2 := makeDynHTTPMock("jwt-a2", http.MethodGet, "svc.local", "/jobs/"+u1, "", "", `{"step":2}`, recAt.Add(time.Second))
		mJWT2.Spec.HTTPReq.Header["Authorization"] = jwtAliceRec2
		mJWTBob := makeDynHTTPMock("jwt-bob", http.MethodGet, "svc.local", "/jobs/"+u1, "", "", `{"error":"forbidden"}`, recAt.Add(2*time.Second))
		mJWTBob.Spec.HTTPReq.Header["Authorization"] = jwtBobRec
		mJWTBob.Spec.HTTPResp.StatusCode = http.StatusForbidden
		mmJWT := stageFilledDynamicMM(t, "tc-live-repeat-jwt-get", []*models.Mock{mJWT1, mJWT2, mJWTBob}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWT, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"step":1}` {
			t.Fatalf("JWT GET Alice #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWT, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"step":2}` {
			t.Fatalf("JWT GET Alice #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWT, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive2})); st != http.StatusOK || b != `{"step":2}` {
			t.Fatalf("JWT GET Alice #3 (new jti) must repeat last answer, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWT, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtBobLive})); st != http.StatusForbidden || b != `{"error":"forbidden"}` {
			t.Fatalf("JWT GET Bob must stay isolated and get 403, got status=%d body=%q", st, b)
		}

		// Write side for two JWTs of one user (1, 2, refused) + Bob's own recording.
		mJWTP1 := makeDynHTTPMock("jwt-pa1", http.MethodPost, "svc.local", "/jobs/"+u1+"/events", "application/json", `{"took":"1ms"}`, `{"w":1}`, recAt)
		mJWTP1.Spec.HTTPReq.Header["Authorization"] = jwtAliceRec1
		mJWTP2 := makeDynHTTPMock("jwt-pa2", http.MethodPost, "svc.local", "/jobs/"+u1+"/events", "application/json", `{"took":"1ms"}`, `{"w":2}`, recAt.Add(time.Second))
		mJWTP2.Spec.HTTPReq.Header["Authorization"] = jwtAliceRec2
		mJWTPBob := makeDynHTTPMock("jwt-pbob", http.MethodPost, "svc.local", "/jobs/"+u1+"/events", "application/json", `{"took":"1ms"}`, `{"w":"bob"}`, recAt.Add(2*time.Second))
		mJWTPBob.Spec.HTTPReq.Header["Authorization"] = jwtBobRec
		mJWTPBob.Spec.HTTPResp.StatusCode = http.StatusForbidden
		mmJWTP := stageFilledDynamicMM(t, "tc-live-repeat-jwt-post", []*models.Mock{mJWTP1, mJWTP2, mJWTPBob}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWTP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"w":1}` {
			t.Fatalf("JWT POST Alice #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWTP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive2})); st != http.StatusOK || b != `{"w":2}` {
			t.Fatalf("JWT POST Alice #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWTP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive2})); st == http.StatusOK {
			t.Fatalf("JWT POST Alice #3 must be refused (never cross to Bob), got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmJWTP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtBobLive})); st != http.StatusForbidden || b != `{"w":"bob"}` {
			t.Fatalf("JWT POST Bob must still get its own 403 recording, got status=%d body=%q", st, b)
		}

		// 4) Secret masking ON:
		//    (4a) Masked per-call SigV4 HEAD 404 -> PUT -> HEAD 200 (distinct masked texts per call).
		mMS3H1 := makeDynHTTPMock("ms3-head-1", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "", "", "", recAt)
		mMS3H1.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 REDACTED_s3_1"
		mMS3H1.Noise = []string{`^REDACTED_s3_1$`}
		mMS3H1.Spec.HTTPResp.StatusCode = http.StatusNotFound
		mMS3Put := makeDynHTTPMock("ms3-put", http.MethodPut, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "text/csv", "a,b\n1,2\n", "", recAt.Add(time.Second))
		mMS3Put.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 REDACTED_s3_put"
		mMS3Put.Noise = []string{`^REDACTED_s3_put$`}
		mMS3H2 := makeDynHTTPMock("ms3-head-2", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv", "", "", "", recAt.Add(2*time.Second))
		mMS3H2.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 REDACTED_s3_2"
		mMS3H2.Noise = []string{`^REDACTED_s3_2$`}
		mmMS3 := stageFilledDynamicMM(t, "tc-live-repeat-masked-sigv4-head", []*models.Mock{mMS3H1, mMS3Put, mMS3H2}, recAt)
		if st, _, _ := sendDynamicRawHTTP(t, h, mmMS3, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "", "", map[string]string{"Authorization": sigV4Live1})); st != http.StatusNotFound {
			t.Fatalf("Masked SigV4 HEAD #1: status=%d, want 404", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmMS3, makeRawReq(http.MethodPut, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "text/csv", "a,b\n1,2\n", map[string]string{"Authorization": sigV4PutL})); st != http.StatusOK {
			t.Fatalf("Masked SigV4 PUT: status=%d, want 200", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmMS3, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+v1+".csv", "", "", map[string]string{"Authorization": sigV4Live1})); st != http.StatusOK {
			t.Fatalf("Masked SigV4 HEAD #2 must advance to unused 200 recording, got status=%d", st)
		}

		//    (4b) Masked SQS send_message twice (distinct masked texts per call) -> 1, 2, refused.
		mMSQS1 := makeDynHTTPMock("msqs-1", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"1ms"}`, `{"msg":1}`, recAt)
		mMSQS1.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 REDACTED_sqs_1"
		mMSQS1.Noise = []string{`^REDACTED_sqs_1$`}
		mMSQS2 := makeDynHTTPMock("msqs-2", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/json", `{"action":"SendMessage","took":"1ms"}`, `{"msg":2}`, recAt.Add(time.Second))
		mMSQS2.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 REDACTED_sqs_2"
		mMSQS2.Noise = []string{`^REDACTED_sqs_2$`}
		mmMSQS := stageFilledDynamicMM(t, "tc-live-repeat-masked-sqs", []*models.Mock{mMSQS1, mMSQS2}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMSQS, sqsLiveReq); st != http.StatusOK || b != `{"msg":1}` {
			t.Fatalf("Masked SQS #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMSQS, sqsLiveReq); st != http.StatusOK || b != `{"msg":2}` {
			t.Fatalf("Masked SQS #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMSQS, sqsLiveReq); st == http.StatusOK {
			t.Fatalf("Masked SQS #3 must be refused, got 200 body=%q", b)
		}

		//    (4c) Fixed masked token of Alice (recorded twice with same masked text)
		//         never crosses to Bob's masked recording on Alice's 3rd call.
		mMF1 := makeDynHTTPMock("mf-alice-1", http.MethodGet, "orders.local", "/orders/"+u1, "", "", `{"alice":1}`, recAt)
		mMF1.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_alice"
		mMF1.Noise = []string{`^REDACTED_alice$`}
		mMF2 := makeDynHTTPMock("mf-alice-2", http.MethodGet, "orders.local", "/orders/"+u1, "", "", `{"alice":2}`, recAt.Add(time.Second))
		mMF2.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_alice"
		mMF2.Noise = []string{`^REDACTED_alice$`}
		mMFBob := makeDynHTTPMock("mf-bob", http.MethodGet, "orders.local", "/orders/"+u1, "", "", `{"error":"forbidden"}`, recAt.Add(2*time.Second))
		mMFBob.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_bob"
		mMFBob.Noise = []string{`^REDACTED_bob$`}
		mMFBob.Spec.HTTPResp.StatusCode = http.StatusForbidden
		mmMF := stageFilledDynamicMM(t, "tc-live-repeat-masked-fixed-alice-bob", []*models.Mock{mMF1, mMF2, mMFBob}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMF, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"alice":1}` {
			t.Fatalf("Fixed masked Alice #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMF, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"alice":2}` {
			t.Fatalf("Fixed masked Alice #2 (same masked text) must advance to alice-2: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMF, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"alice":2}` {
			t.Fatalf("Fixed masked Alice #3 must repeat alice-2 and NEVER take Bob's 403: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMF, makeRawReq(http.MethodGet, "orders.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtBobLive})); st != http.StatusForbidden || b != `{"error":"forbidden"}` {
			t.Fatalf("Fixed masked Bob must still get Bob's 403: status=%d body=%q", st, b)
		}

		//    (4d) Masked per-call JWTs of one user (distinct masked texts per call)
		//         advance 1 -> 2 for both reads and writes (3rd write refused).
		mMJG1 := makeDynHTTPMock("mjg-1", http.MethodGet, "svc.local", "/jobs/"+u1, "", "", `{"j":1}`, recAt)
		mMJG1.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_jwt_g1"
		mMJG1.Noise = []string{`^REDACTED_jwt_g1$`}
		mMJG2 := makeDynHTTPMock("mjg-2", http.MethodGet, "svc.local", "/jobs/"+u1, "", "", `{"j":2}`, recAt.Add(time.Second))
		mMJG2.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_jwt_g2"
		mMJG2.Noise = []string{`^REDACTED_jwt_g2$`}
		mmMJG := stageFilledDynamicMM(t, "tc-live-repeat-masked-jwt-get", []*models.Mock{mMJG1, mMJG2}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMJG, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"j":1}` {
			t.Fatalf("Masked JWT GET #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMJG, makeRawReq(http.MethodGet, "svc.local", "/jobs/"+v1, "", "", map[string]string{"Authorization": jwtAliceLive2})); st != http.StatusOK || b != `{"j":2}` {
			t.Fatalf("Masked JWT GET #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		mMJP1 := makeDynHTTPMock("mjp-1", http.MethodPost, "svc.local", "/jobs/"+u1+"/events", "application/json", `{"took":"1ms"}`, `{"jw":1}`, recAt)
		mMJP1.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_jwt_p1"
		mMJP1.Noise = []string{`^REDACTED_jwt_p1$`}
		mMJP2 := makeDynHTTPMock("mjp-2", http.MethodPost, "svc.local", "/jobs/"+u1+"/events", "application/json", `{"took":"1ms"}`, `{"jw":2}`, recAt.Add(time.Second))
		mMJP2.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_jwt_p2"
		mMJP2.Noise = []string{`^REDACTED_jwt_p2$`}
		mmMJP := stageFilledDynamicMM(t, "tc-live-repeat-masked-jwt-post", []*models.Mock{mMJP1, mMJP2}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMJP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive1})); st != http.StatusOK || b != `{"jw":1}` {
			t.Fatalf("Masked JWT POST #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMJP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive2})); st != http.StatusOK || b != `{"jw":2}` {
			t.Fatalf("Masked JWT POST #2 must advance to unused recording, got status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmMJP, makeRawReq(http.MethodPost, "svc.local", "/jobs/"+v1+"/events", "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": jwtAliceLive2})); st == http.StatusOK {
			t.Fatalf("Masked JWT POST #3 must be refused, got 200 body=%q", b)
		}

		//    (4e) Presigned SigV4 URLs with rotating date/signature/session token advance cleanly.
		mPreH1 := makeDynHTTPMock("pre-head-1", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", "", "", recAt)
		mPreH1.Spec.HTTPResp.StatusCode = http.StatusNotFound
		mPreH2 := makeDynHTTPMock("pre-head-2", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100005Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Security-Token=tok1&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", "", "", recAt.Add(2*time.Second))
		mmPre := stageFilledDynamicMM(t, "tc-live-repeat-presigned-sigv4", []*models.Mock{mPreH1, mPreH2}, recAt)
		preLiveURI1 := "/bucket/" + v1 + ".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAOTHERKEY12345678%2F20261225%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261225T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		preLiveURI2 := "/bucket/" + v1 + ".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAOTHERKEY12345678%2F20261225%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261225T100002Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Security-Token=tok2&X-Amz-Signature=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
		if st, _, _ := sendDynamicRawHTTP(t, h, mmPre, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", preLiveURI1, "", "", nil)); st != http.StatusNotFound {
			t.Fatalf("Presigned SigV4 HEAD #1: status=%d, want 404", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmPre, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", preLiveURI2, "", "", nil)); st != http.StatusOK {
			t.Fatalf("Presigned SigV4 HEAD #2 must advance to unused 200 recording, got status=%d", st)
		}

		// 5) Single-use GET message delivery (SQS Query ReceiveMessage with <Message>)
		//    must NOT repeat once consumed.
		sqsDeliveryBody := `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m-1</MessageId><Body>job-1</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`
		mSQSDeliv := makeDynHTTPMock("sqs-get-deliv", http.MethodGet, "sqs.us-east-1.amazonaws.com", "/123456789012/queue-"+u1+"?Action=ReceiveMessage&Version=2012-11-05", "", "", sqsDeliveryBody, recAt)
		mmSQSDeliv := stageFilledDynamicMM(t, "tc-live-repeat-sqs-delivery", []*models.Mock{mSQSDeliv}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSQSDeliv, makeRawReq(http.MethodGet, "sqs.us-east-1.amazonaws.com", "/123456789012/queue-"+v1+"?Action=ReceiveMessage&Version=2012-11-05", "", "", nil)); st != http.StatusOK || b != sqsDeliveryBody {
			t.Fatalf("SQS GET delivery #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSQSDeliv, makeRawReq(http.MethodGet, "sqs.us-east-1.amazonaws.com", "/123456789012/queue-"+v1+"?Action=ReceiveMessage&Version=2012-11-05", "", "", nil)); st == http.StatusOK {
			t.Fatalf("SQS GET delivery #2 must be refused (single-use message delivery), got 200 body=%q", b)
		}

		// 6) Azure user-delegation SAS signing timestamps (skt/ske) refresh cleanly.
		mAzSAS := makeDynHTTPMock("az-sas-deleg", http.MethodGet, "acct.blob.core.windows.net", "/exports/report.csv?sv=2022-11-02&sr=b&sp=r&skoid=aaaaaaaa-1111-2222-3333-444444444444&sktid=bbbbbbbb-1111-2222-3333-444444444444&skt=2026-12-24T09:00:00Z&ske=2026-12-24T11:00:00Z&st=2026-12-24T09:30:00Z&se=2026-12-24T10:30:00Z&sig=oldSigTokenABC123456789", "", "", `col1,col2`, recAt)
		mmAzSAS := stageFilledDynamicMM(t, "tc-az-user-delegation-sas", []*models.Mock{mAzSAS}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmAzSAS, makeRawReq(http.MethodGet, "acct.blob.core.windows.net", "/exports/report.csv?sv=2022-11-02&sr=b&sp=r&skoid=aaaaaaaa-1111-2222-3333-444444444444&sktid=bbbbbbbb-1111-2222-3333-444444444444&skt=2026-12-25T09:00:00Z&ske=2026-12-25T11:00:00Z&st=2026-12-25T09:30:00Z&se=2026-12-25T10:30:00Z&sig=newSigTokenXYZ987654321", "", "", nil)); st != http.StatusOK || b != `col1,col2` {
			t.Fatalf("Azure user-delegation SAS (skt/ske) must serve: status=%d body=%q", st, b)
		}

		// 7) Sub-less JWTs (Django user_id / Node userId) and constant-sub JWTs:
		//    (7a) U 200, U 200, S 403 -> 200, 200, 403
		//    (7b) U1, S, U2 -> U1, S, U2
		//    (7c) POST U, U, S with unclear field -> 1, 2, 3
		jwtNoSubU1 := "Bearer " + makeJWT(`{"user_id":101,"iat":1766570401,"exp":1766574001}`, "sig-nosub-u1-1234567890")
		jwtNoSubU2 := "Bearer " + makeJWT(`{"user_id":101,"iat":1766570402,"exp":1766574002}`, "sig-nosub-u2-1234567890")
		jwtNoSubS := "Bearer " + makeJWT(`{"user_id":999,"iat":1766570403,"exp":1766574003}`, "sig-nosub-s1-1234567890")
		jwtNoSubULive1 := "Bearer " + makeJWT(`{"user_id":101,"iat":1766656801,"exp":1766660401}`, "sig-nosub-ul1-123456789")
		jwtNoSubULive2 := "Bearer " + makeJWT(`{"user_id":101,"iat":1766656802,"exp":1766660402}`, "sig-nosub-ul2-123456789")
		jwtNoSubSLive := "Bearer " + makeJWT(`{"user_id":999,"iat":1766656801,"exp":1766660401}`, "sig-nosub-sl1-123456789")

		mNS1 := makeDynHTTPMock("ns-u1", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"u":1}`, recAt)
		mNS1.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU1
		mNS2 := makeDynHTTPMock("ns-u2", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"u":2}`, recAt.Add(time.Second))
		mNS2.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU2
		mNSS := makeDynHTTPMock("ns-s", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"err":"forbidden"}`, recAt.Add(2*time.Second))
		mNSS.Spec.HTTPReq.Header["Authorization"] = jwtNoSubS
		mNSS.Spec.HTTPResp.StatusCode = http.StatusForbidden
		mmNS := stageFilledDynamicMM(t, "tc-nosub-jwt-uus", []*models.Mock{mNS1, mNS2, mNSS}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmNS, makeRawReq(http.MethodGet, "django.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtNoSubULive1})); st != http.StatusOK || b != `{"u":1}` {
			t.Fatalf("no-sub JWT U #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmNS, makeRawReq(http.MethodGet, "django.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtNoSubULive2})); st != http.StatusOK || b != `{"u":2}` {
			t.Fatalf("no-sub JWT U #2: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmNS, makeRawReq(http.MethodGet, "django.local", "/orders/"+v1, "", "", map[string]string{"Authorization": jwtNoSubSLive})); st != http.StatusForbidden || b != `{"err":"forbidden"}` {
			t.Fatalf("no-sub JWT S must get 403, not U's 200: status=%d body=%q", st, b)
		}

		// Interleaved U1, S, U2 -> U1, S, U2.
		mNI1 := makeDynHTTPMock("ni-u1", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"seq":"u1"}`, recAt)
		mNI1.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU1
		mNIS := makeDynHTTPMock("ni-s", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"seq":"s"}`, recAt.Add(time.Second))
		mNIS.Spec.HTTPReq.Header["Authorization"] = jwtNoSubS
		mNI2 := makeDynHTTPMock("ni-u2", http.MethodGet, "django.local", "/orders/"+u1, "", "", `{"seq":"u2"}`, recAt.Add(2*time.Second))
		mNI2.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU2
		mmNI := stageFilledDynamicMM(t, "tc-nosub-jwt-usu", []*models.Mock{mNI1, mNIS, mNI2}, recAt)
		for _, tc := range []struct {
			tok  string
			want string
		}{
			{jwtNoSubULive1, `{"seq":"u1"}`},
			{jwtNoSubSLive, `{"seq":"s"}`},
			{jwtNoSubULive2, `{"seq":"u2"}`},
		} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmNI, makeRawReq(http.MethodGet, "django.local", "/orders/"+v1, "", "", map[string]string{"Authorization": tc.tok})); st != http.StatusOK || b != tc.want {
				t.Fatalf("no-sub interleaved want %s, got status=%d body=%q", tc.want, st, b)
			}
		}

		// POST U, U, S with unclear body field -> 1, 2, 3.
		mNP1 := makeDynHTTPMock("np-u1", http.MethodPost, "django.local", "/orders/"+u1, "application/json", `{"took":"1ms"}`, `{"n":1}`, recAt)
		mNP1.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU1
		mNP2 := makeDynHTTPMock("np-u2", http.MethodPost, "django.local", "/orders/"+u1, "application/json", `{"took":"1ms"}`, `{"n":2}`, recAt.Add(time.Second))
		mNP2.Spec.HTTPReq.Header["Authorization"] = jwtNoSubU2
		mNPS := makeDynHTTPMock("np-s", http.MethodPost, "django.local", "/orders/"+u1, "application/json", `{"took":"1ms"}`, `{"n":3}`, recAt.Add(2*time.Second))
		mNPS.Spec.HTTPReq.Header["Authorization"] = jwtNoSubS
		mmNP := stageFilledDynamicMM(t, "tc-nosub-jwt-post", []*models.Mock{mNP1, mNP2, mNPS}, recAt)
		for _, tc := range []struct {
			tok  string
			want string
		}{
			{jwtNoSubULive1, `{"n":1}`},
			{jwtNoSubULive2, `{"n":2}`},
			{jwtNoSubSLive, `{"n":3}`},
		} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmNP, makeRawReq(http.MethodPost, "django.local", "/orders/"+v1, "application/json", `{"took":"2ms"}`, map[string]string{"Authorization": tc.tok})); st != http.StatusOK || b != tc.want {
				t.Fatalf("no-sub POST want %s, got status=%d body=%q", tc.want, st, b)
			}
		}

		// 8) Azure SharedKey twice with rotating signatures -> 1, 2; plus masked presigned SigV4 URL HEAD 404 -> PUT -> HEAD 200.
		mAzSK1 := makeDynHTTPMock("az-sk-1", http.MethodGet, "acct.blob.core.windows.net", "/jobs/"+u1, "", "", `{"copy":"pending"}`, recAt)
		mAzSK1.Spec.HTTPReq.Header["Authorization"] = "SharedKey myacct:AAAA1111BBBB2222CCCC3333=="
		mAzSK2 := makeDynHTTPMock("az-sk-2", http.MethodGet, "acct.blob.core.windows.net", "/jobs/"+u1, "", "", `{"copy":"success"}`, recAt.Add(time.Second))
		mAzSK2.Spec.HTTPReq.Header["Authorization"] = "SharedKey myacct:DDDD4444EEEE5555FFFF6666=="
		mmAzSK := stageFilledDynamicMM(t, "tc-sharedkey-poll", []*models.Mock{mAzSK1, mAzSK2}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmAzSK, makeRawReq(http.MethodGet, "acct.blob.core.windows.net", "/jobs/"+v1, "", "", map[string]string{"Authorization": "SharedKey myacct:LIVE11112222333344445555=="})); st != http.StatusOK || b != `{"copy":"pending"}` {
			t.Fatalf("SharedKey #1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmAzSK, makeRawReq(http.MethodGet, "acct.blob.core.windows.net", "/jobs/"+v1, "", "", map[string]string{"Authorization": "SharedKey myacct:LIVE66667777888899990000=="})); st != http.StatusOK || b != `{"copy":"success"}` {
			t.Fatalf("SharedKey #2 must advance to unused recording: status=%d body=%q", st, b)
		}

		// Masked presigned SigV4 URL (masked access key in X-Amz-Credential) HEAD 404 -> HEAD 200.
		mMPre1 := makeDynHTTPMock("mpre-head-1", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=%5BREDACTED%5D%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", "", "", recAt)
		mMPre1.Spec.HTTPResp.StatusCode = http.StatusNotFound
		mMPre2 := makeDynHTTPMock("mpre-head-2", http.MethodHead, "s3.us-east-1.amazonaws.com", "/bucket/"+u1+".csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=%5BREDACTED%5D%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100005Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", "", "", recAt.Add(time.Second))
		mmMPre := stageFilledDynamicMM(t, "tc-masked-presigned-sigv4", []*models.Mock{mMPre1, mMPre2}, recAt)
		if st, _, _ := sendDynamicRawHTTP(t, h, mmMPre, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", preLiveURI1, "", "", nil)); st != http.StatusNotFound {
			t.Fatalf("Masked presigned SigV4 HEAD #1: status=%d, want 404", st)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmMPre, makeRawReq(http.MethodHead, "s3.us-east-1.amazonaws.com", preLiveURI2, "", "", nil)); st != http.StatusOK {
			t.Fatalf("Masked presigned SigV4 HEAD #2 must advance to 200, got status=%d", st)
		}

		// 9) Cross-test cold-cache isolation for sub-less JWT ({iss, userId}), constant-sub JWT,
		//    and byte-equal minimal {iat, exp} token (never refused).
		nodeU1 := "Bearer " + makeJWT(`{"iss":"app","userId":1,"iat":100}`, "sig-cc-node-u1-1234567890")
		nodeU2 := "Bearer " + makeJWT(`{"iss":"app","userId":2,"iat":100}`, "sig-cc-node-u2-1234567890")
		nodeU2Live := "Bearer " + makeJWT(`{"iss":"app","userId":2,"iat":200}`, "sig-cc-node-u2l-123456789")
		constSubU1 := "Bearer " + makeJWT(`{"sub":"auth","userId":1,"iat":100}`, "sig-cc-cs-u1-1234567890")
		constSubU2 := "Bearer " + makeJWT(`{"sub":"auth","userId":2,"iat":100}`, "sig-cc-cs-u2-1234567890")
		constSubU2Live := "Bearer " + makeJWT(`{"sub":"auth","userId":2,"iat":200}`, "sig-cc-cs-u2l-123456789")
		minTok := "Bearer " + makeJWT(`{"iat":100,"exp":200}`, "sig-cc-min-1234567890")

		mCCNode1 := makeDynHTTPMock("cc-node-u1", http.MethodGet, "nodecc.local", "/v1/me", "", "", `{"user":1}`, recAt.Add(time.Second))
		mCCNode1.Spec.HTTPReq.Header["Authorization"] = nodeU1
		mCCNode2 := makeDynHTTPMock("cc-node-u2", http.MethodGet, "nodecc.local", "/v1/me", "", "", `{"user":2}`, recAt.Add(11*time.Second))
		mCCNode2.Spec.HTTPReq.Header["Authorization"] = nodeU2
		mCCCS1 := makeDynHTTPMock("cc-cs-u1", http.MethodGet, "nodecc.local", "/v1/profile", "", "", `{"cs":1}`, recAt.Add(2*time.Second))
		mCCCS1.Spec.HTTPReq.Header["Authorization"] = constSubU1
		mCCCS2 := makeDynHTTPMock("cc-cs-u2", http.MethodGet, "nodecc.local", "/v1/profile", "", "", `{"cs":2}`, recAt.Add(12*time.Second))
		mCCCS2.Spec.HTTPReq.Header["Authorization"] = constSubU2
		mCCMin := makeDynHTTPMock("cc-min", http.MethodGet, "nodecc.local", "/v1/min", "", "", `{"min":"ok"}`, recAt.Add(3*time.Second))
		mCCMin.Spec.HTTPReq.Header["Authorization"] = minTok
		mCCOwn3 := makeDynHTTPMock("cc-own-3", http.MethodGet, "nodecc.local", "/v1/ping", "", "", `{"ok":1}`, recAt.Add(21*time.Second))

		diskCC, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget cc: %v", err)
		}
		t.Cleanup(func() { _ = diskCC.Close() })
		for _, m := range []*models.Mock{mCCNode1, mCCNode2, mCCCS1, mCCCS2, mCCMin, mCCOwn3} {
			if err := diskCC.Add(m); err != nil {
				t.Fatalf("diskCC.Add(%s): %v", m.Name, err)
			}
		}
		diskCC.Finalize()
		mmCC := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCC.Close)
		mmCC.ResetForReplaySession()
		mmCC.ArmSetFence()
		mmCC.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-cc-1", Start: recAt, End: recAt.Add(8 * time.Second)},
			{TestCase: "tc-cc-2", Start: recAt.Add(10 * time.Second), End: recAt.Add(18 * time.Second)},
			{TestCase: "tc-cc-3", Start: recAt.Add(20 * time.Second), End: recAt.Add(28 * time.Second)},
		})
		mmCC.SetColdCacheSource(diskCC.RangeKeysMeta)
		mmCC.SetColdCacheOwners(map[string]string{
			mCCNode1.Name: "tc-cc-1",
			mCCCS1.Name:   "tc-cc-1",
			mCCMin.Name:   "tc-cc-1",
			mCCNode2.Name: "tc-cc-2",
			mCCCS2.Name:   "tc-cc-2",
			mCCOwn3.Name:  "tc-cc-3",
		}, []string{"tc-cc-1", "tc-cc-2", "tc-cc-3"}, nil, false)
		mmCC.SetMocksWithWindow([]*models.Mock{mCCOwn3}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmCC.ServeExactTest("tc-cc-3", []*models.Mock{mCCOwn3})

		if st, b, _ := sendDynamicRawHTTP(t, h, mmCC, makeRawReq(http.MethodGet, "nodecc.local", "/v1/me", "", "", map[string]string{"Authorization": nodeU2Live})); st != http.StatusOK || b != `{"user":2}` {
			t.Fatalf("cold-cache sub-less JWT user 2 must get user 2 (never user 1): status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmCC, makeRawReq(http.MethodGet, "nodecc.local", "/v1/profile", "", "", map[string]string{"Authorization": constSubU2Live})); st != http.StatusOK || b != `{"cs":2}` {
			t.Fatalf("cold-cache constant-sub JWT user 2 must get user 2 (never user 1): status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmCC, makeRawReq(http.MethodGet, "nodecc.local", "/v1/min", "", "", map[string]string{"Authorization": minTok})); st != http.StatusOK || b != `{"min":"ok"}` {
			t.Fatalf("cold-cache byte-equal minimal {iat,exp} token must serve: status=%d body=%q", st, b)
		}
	})

	t.Run("three_simultaneous_parallel_get_d1_d1_d2", func(t *testing.T) {
		m1 := makeDynHTTPMock("par3-d1", http.MethodGet, "fx.local", "/rates?date=2026-11-24", "", "", `{"rate":1}`, recAt)
		m2 := makeDynHTTPMock("par3-d2", http.MethodGet, "fx.local", "/rates?date=2026-11-25", "", "", `{"rate":2}`, recAt.Add(time.Millisecond))
		mm := stageFilledDynamicMM(t, "tc-par3-d1d1d2", []*models.Mock{m1, m2}, recAt)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(30 * time.Second), true })

		start := make(chan struct{})
		type res struct {
			st   int
			body string
		}
		out := make([]res, 3)
		urls := []string{"/rates?date=2026-11-24", "/rates?date=2026-11-24", "/rates?date=2026-11-25"}
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "fx.local", urls[idx], "", "", nil))
				out[idx] = res{st: st, body: b}
			}(i)
		}
		close(start)
		wg.Wait()
		if out[0].st != http.StatusOK || out[0].body != `{"rate":1}` {
			t.Fatalf("simultaneous d1 #1: got status=%d body=%q, want 200 rate:1", out[0].st, out[0].body)
		}
		if out[1].st != http.StatusOK || out[1].body != `{"rate":1}` {
			t.Fatalf("simultaneous d1 #2: got status=%d body=%q, want 200 rate:1", out[1].st, out[1].body)
		}
		if out[2].st != http.StatusOK || out[2].body != `{"rate":2}` {
			t.Fatalf("simultaneous d2: got status=%d body=%q, want 200 rate:2", out[2].st, out[2].body)
		}
	})
}

func TestStrictHTTP_SignedBodyURLReorderedQueryEmbeddedHeadersAndEnvCopySource(t *testing.T) {
	recAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))

	const (
		recUUID  = "11111111-1111-4111-8111-111111111111"
		liveUUID = "22222222-2222-4222-8222-222222222222"
		recSig   = "3f8a1c429c2d4b7e8a516d4e2f90a1b24c6d8e0f1a2b3c4d5e6f7a8b9c0d1e2f"
		liveSig  = "7e4c9b182a9b4d1f9c835b7a1e30c4d56e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b"
	)

	nowAt := time.Now().UTC().Truncate(time.Second)
	// 1. Signed download URL in JSON body pointing to a fresh UUID filename.
	recSigned := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		recUUID, recAt.Format("20060102"), recAt.Format("20060102T150405Z"), recSig)
	liveSigned := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		liveUUID, nowAt.Format("20060102"), nowAt.Format("20060102T150405Z"), liveSig)
	badPathSigned := fmt.Sprintf("https://bucket.s3.amazonaws.com/invoices/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		liveUUID, nowAt.Format("20060102"), nowAt.Format("20060102T150405Z"), liveSig)
	badExpSigned := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=900&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		liveUUID, nowAt.Format("20060102"), nowAt.Format("20060102T150405Z"), liveSig)
	mSigned := makeDynHTTPMock("signed-fresh-file", http.MethodPost, "hooks.local", "/v1/send-link", "application/json",
		fmt.Sprintf(`{"url":%q}`, recSigned), fmt.Sprintf(`{"file":"%s.pdf"}`, recUUID), recAt)

	// 2. Reordered URL query params + prose ending in " elements" + callback host.
	mReorderedURL := makeDynHTTPMock("reordered-url-query", http.MethodPost, "hooks.local", "/v1/reordered-url", "application/json",
		`{"link":"https://app.example.com/items?a=1&b=2","text":"Indexed 120 elements"}`, `{"ok":"reordered"}`, recAt.Add(time.Second))
	mCallbackHost := makeDynHTTPMock("callback-host", http.MethodPost, "hooks.local", "/v1/callback", "application/json",
		`{"callback":"https://10.0.1.5:8080/hook"}`, `{"ok":"cb"}`, recAt.Add(2*time.Second))
	mPublicCallback := makeDynHTTPMock("public-callback-host", http.MethodPost, "hooks.local", "/v1/public-callback", "application/json",
		`{"callback":"https://hooks.stripe.com/cb"}`, `{"ok":"pub"}`, recAt.Add(2500*time.Millisecond))

	// 3. CopyObject percent-encoding equivalent X-Amz-Copy-Source (dynSame path, no nil panic).
	mCopyEnc := makeDynHTTPMock("copy-enc", http.MethodPut, "s3.local", "/bucket/out.pdf", "", "", `{"copied":"enc"}`, recAt.Add(3*time.Second))
	mCopyEnc.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "/bucket/my%20file.pdf"

	// 4. multipart/mixed application/http batch with inner X-HTTP-Method-Override.
	recBatch := "--batch1\r\nContent-Type: application/http\r\n\r\nPOST /v1/items/" + recUUID + " HTTP/1.1\r\nX-HTTP-Method-Override: PATCH\r\nContent-Type: application/json\r\n\r\n{\"v\":1}\r\n--batch1--\r\n"
	liveBatchSameHdr := "--batch2\r\nContent-Type: application/http\r\n\r\nPOST /v1/items/" + liveUUID + " HTTP/1.1\r\nX-HTTP-Method-Override: PATCH\r\nContent-Type: application/json\r\n\r\n{\"v\":1}\r\n--batch2--\r\n"
	liveBatchDiffHdr := "--batch2\r\nContent-Type: application/http\r\n\r\nPOST /v1/items/" + liveUUID + " HTTP/1.1\r\nX-HTTP-Method-Override: DELETE\r\nContent-Type: application/json\r\n\r\n{\"v\":1}\r\n--batch2--\r\n"
	mBatch := makeDynHTTPMock("gcp-batch-hdr", http.MethodPost, "gcp.local", "/batch", "multipart/mixed; boundary=batch1", recBatch, `{"batch":"ok"}`, recAt.Add(4*time.Second))

	mm := stageFilledDynamicMM(t, "tc-final-delta", []*models.Mock{mSigned, mReorderedURL, mCallbackHost, mPublicCallback, mCopyEnc, mBatch}, recAt)

	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/send-link", "application/json", fmt.Sprintf(`{"url":%q}`, badPathSigned), nil)); st == http.StatusOK {
		t.Fatalf("signed URL with different static filename must be refused")
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/send-link", "application/json", fmt.Sprintf(`{"url":%q}`, badExpSigned), nil)); st == http.StatusOK {
		t.Fatalf("signed URL with changed X-Amz-Expires must be refused")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/send-link", "application/json", fmt.Sprintf(`{"url":%q}`, liveSigned), nil)); st != http.StatusOK || b != fmt.Sprintf(`{"file":"%s.pdf"}`, liveUUID) {
		t.Fatalf("signed URL with fresh UUID filename must be served & echoed: status=%d body=%q", st, b)
	}

	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/reordered-url", "application/json", `{"link":"https://app.example.com/items?b=2&a=1","text":"Indexed 125 elements"}`, nil)); st != http.StatusOK || b != `{"ok":"reordered"}` {
		t.Fatalf("reordered URL query + 'elements' prose must be served: status=%d body=%q", st, b)
	}

	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/public-callback", "application/json", `{"callback":"https://evil.other.com/cb"}`, nil)); st == http.StatusOK {
		t.Fatalf("callback URL with different static public domain must be refused")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "hooks.local", "/v1/callback", "application/json", `{"callback":"https://10.0.2.9:8080/hook"}`, nil)); st != http.StatusOK || b != `{"ok":"cb"}` {
		t.Fatalf("callback URL with ephemeral private IP must be served: status=%d body=%q", st, b)
	}

	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/out.pdf", "", "", map[string]string{"X-Amz-Copy-Source": "/bucket/my file.pdf"})); st != http.StatusOK || b != `{"copied":"enc"}` {
		t.Fatalf("percent-encoding equivalent X-Amz-Copy-Source must serve without panic: status=%d body=%q", st, b)
	}

	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "gcp.local", "/batch", "multipart/mixed; boundary=batch2", liveBatchDiffHdr, nil)); st == http.StatusOK {
		t.Fatalf("multipart/mixed application/http batch with changed inner X-HTTP-Method-Override must be refused")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "gcp.local", "/batch", "multipart/mixed; boundary=batch2", liveBatchSameHdr, nil)); st != http.StatusOK || b != `{"batch":"ok"}` {
		t.Fatalf("multipart/mixed application/http batch with same inner meaning header must serve: status=%d body=%q", st, b)
	}

	// 5. Env-rewritten X-Amz-Copy-Source path segment must serve (not return false with no reason).
	mCopyEnv := makeDynHTTPMock("copy-env", http.MethodPut, "s3.local", "/bucket/env.pdf", "", "", `{"copied":"env"}`, recAt.Add(5*time.Second))
	mCopyEnv.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "/prod-bucket/file.pdf"
	mmEnv := stageFilledDynamicMM(t, "tc-copy-env", []*models.Mock{mCopyEnv}, recAt)
	envrewrite.Register(stubFinalEnvMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envCtx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
		{Key: "BUCKET", Recorded: "prod-bucket", Replayed: "stage-bucket"},
	})
	app, agent := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(envCtx, agent, &models.ConditionalDstCfg{}, mmEnv, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	rawEnv := makeRawReq(http.MethodPut, "s3.local", "/bucket/env.pdf", "", "", map[string]string{"X-Amz-Copy-Source": "/stage-bucket/file.pdf"})
	go func() { _, _ = app.Write(rawEnv) }()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		<-done
		t.Fatalf("env-rewritten X-Amz-Copy-Source read response: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	if resp.StatusCode != http.StatusOK || string(bodyBytes) != `{"copied":"env"}` {
		t.Fatalf("env-rewritten X-Amz-Copy-Source must serve: status=%d body=%q", resp.StatusCode, string(bodyBytes))
	}

	// 6. piiSuppressed fallback honors --mock-noise-strict.
	mVault := makeDynHTTPMock("vault-pii-strict", http.MethodGet, "secrets.example.internal", "/v1/[REDACTED]", "", "", `{"ok":"vault"}`, recAt.Add(6*time.Second))
	mVault.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "path"}
	mDynAfter := makeDynHTTPMock("dyn-after-pii", http.MethodPost, "api.local", "/v1/events", "application/json", `{"id":"`+recUUID+`"}`, `{"ok":"ev"}`, recAt.Add(7*time.Second))
	mmStrict := stageFilledDynamicMM(t, "tc-pii-noise-strict", []*models.Mock{mVault, mDynAfter}, recAt)
	if st, b, _ := sendDynamicRawHTTP(t, h, mmStrict, makeRawReq(http.MethodGet, "secrets.example.internal", "/v1/secret-path", "", "", nil)); st != http.StatusOK || b != `{"ok":"vault"}` {
		t.Fatalf("vault PII call 1: status=%d body=%q", st, b)
	}
	app2, agent2 := net.Pipe()
	done2 := make(chan error, 1)
	go func() {
		done2 <- h.MockOutgoing(context.Background(), agent2, &models.ConditionalDstCfg{}, mmStrict, models.OutgoingOptions{SchemaNoiseStrict: true})
		_ = agent2.Close()
	}()
	rawStrict := makeRawReq(http.MethodPost, "api.local", "/v1/events", "application/json", `{"id":"`+liveUUID+`"}`, nil)
	go func() { _, _ = app2.Write(rawStrict) }()
	resp2, err := http.ReadResponse(bufio.NewReader(app2), nil)
	if err == nil {
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
	}
	_ = app2.Close()
	<-done2
	if err == nil && resp2.StatusCode == http.StatusOK {
		t.Fatalf("piiSuppressed fallback must respect SchemaNoiseStrict=true and not run dynamicval, got 200")
	}

	// 7. Signed body URLs with signing times at another distance from the clock
	// (Azure SAS se 20 minutes off, hour-rounded S3 X-Amz-Date) must be served
	// with a notice, while changed X-Amz-Expires stays refused.
	sasRecExp := recAt.Add(15 * time.Minute).Format(time.RFC3339)
	sasLiveExp := nowAt.Add(35 * time.Minute).Format(time.RFC3339)
	recSAS := fmt.Sprintf("https://acct.blob.core.windows.net/exports/%s.csv?sv=2022-11-02&sp=r&se=%s&sig=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA%%3D", recUUID, sasRecExp)
	liveSAS := fmt.Sprintf("https://acct.blob.core.windows.net/exports/%s.csv?sv=2022-11-02&sp=r&se=%s&sig=BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB%%3D", liveUUID, sasLiveExp)
	mSASDrift := makeDynHTTPMock("sas-se-20m", http.MethodPost, "hooks.local", "/v1/sas-link", "application/json",
		fmt.Sprintf(`{"url":%q}`, recSAS), `{"sas":"ok"}`, recAt.Add(8*time.Second))

	hourRec := recAt.Truncate(time.Hour)
	hourLive := nowAt.Add(-40 * time.Minute).Truncate(time.Hour)
	recS3Hr := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		recUUID, hourRec.Format("20060102"), hourRec.Format("20060102T150405Z"), recSig)
	liveS3Hr := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		liveUUID, hourLive.Format("20060102"), hourLive.Format("20060102T150405Z"), liveSig)
	badS3HrExp := fmt.Sprintf("https://bucket.s3.amazonaws.com/exports/%s.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-Expires=900&X-Amz-SignedHeaders=host&X-Amz-Signature=%s",
		liveUUID, hourLive.Format("20060102"), hourLive.Format("20060102T150405Z"), liveSig)
	mS3Hr := makeDynHTTPMock("s3-hour-rounded", http.MethodPost, "hooks.local", "/v1/s3-hour", "application/json",
		fmt.Sprintf(`{"url":%q}`, recS3Hr), `{"s3":"hour"}`, recAt.Add(9*time.Second))

	// 8. Large (>= 32 KiB) streaming plain JSON body with array length mismatch
	// must be refused (arrayCount flag propagated in streamDiffJSONSpan).
	pad35k := string(bytes.Repeat([]byte("a"), 36000))
	mBigArr := makeDynHTTPMock("big-json-arr-count", http.MethodPost, "hooks.local", "/v1/big-arr", "application/json",
		fmt.Sprintf(`{"pad":%q,"items":[1,2]}`, pad35k), `{"big":"ok"}`, recAt.Add(10*time.Second))

	mmExtra := stageFilledDynamicMM(t, "tc-signed-drift-and-big-arr", []*models.Mock{mSASDrift, mS3Hr, mBigArr}, recAt)
	if st, b, _ := sendDynamicRawHTTP(t, h, mmExtra, makeRawReq(http.MethodPost, "hooks.local", "/v1/sas-link", "application/json", fmt.Sprintf(`{"url":%q}`, liveSAS), nil)); st != http.StatusOK || b != `{"sas":"ok"}` {
		t.Fatalf("Azure SAS URL with se 20m off must be served with notice: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmExtra, makeRawReq(http.MethodPost, "hooks.local", "/v1/s3-hour", "application/json", fmt.Sprintf(`{"url":%q}`, badS3HrExp), nil)); st == http.StatusOK {
		t.Fatalf("hour-rounded S3 URL with changed X-Amz-Expires must stay refused")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmExtra, makeRawReq(http.MethodPost, "hooks.local", "/v1/s3-hour", "application/json", fmt.Sprintf(`{"url":%q}`, liveS3Hr), nil)); st != http.StatusOK || b != `{"s3":"hour"}` {
		t.Fatalf("hour-rounded S3 X-Amz-Date URL must be served with notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmExtra, makeRawReq(http.MethodPost, "hooks.local", "/v1/big-arr", "application/json", fmt.Sprintf(`{"pad":%q,"items":[1,2,3]}`, pad35k), nil)); st == http.StatusOK {
		t.Fatalf("large (>=32 KiB) JSON body with different array length must be refused, got 200 body=%q", b)
	}

	_ = logs.Len()
}

type stubFinalEnvMatcher struct{}

func (stubFinalEnvMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, r := range rewrites {
		if r.Recorded == recorded && r.Replayed == live {
			return []string{r.Key}, true
		}
	}
	return nil, false
}

func (stubFinalEnvMatcher) MatchEmptied(string, []models.EnvRewrite) ([]string, bool) {
	return nil, false
}

func (stubFinalEnvMatcher) MatchJSONBody([]byte, []byte, []models.EnvRewrite) bool {
	return false
}
