package proxy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeStartCheckHTTPMock(kind models.Kind, name, method, rawURL string, hdr map[string]string, reqBody string, status int, respBody string, ts time.Time) *models.Mock {
	mk := &models.Mock{
		Version: models.GetVersion(),
		Kind:    kind,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	if kind == models.HTTP2 {
		mk.Spec.HTTP2Req = &models.HTTP2Req{
			Method:  models.Method(method),
			URL:     rawURL,
			Headers: hdr,
			Body:    reqBody,
		}
		mk.Spec.HTTP2Resp = &models.HTTP2Resp{
			StatusCode: status,
			Body:       respBody,
		}
	} else {
		mk.Spec.HTTPReq = &models.HTTPReq{
			Method: models.Method(method),
			URL:    rawURL,
			Header: hdr,
			Body:   reqBody,
		}
		mk.Spec.HTTPResp = &models.HTTPResp{
			StatusCode: status,
			Body:       respBody,
		}
	}
	return mk
}

// TestAppStartNonSQSActionWritesRepeatAtStart (F-3) proves that non-SQS AWS
// writes (SNS Publish, SES SendEmail, CloudWatch PutMetricData) and ordinary
// application forms containing an Action= field are never treated as SQS
// writes over either HTTP/1.1 or HTTP/2, so pool-only recordings repeat cleanly
// at app start instead of being spent after one use.
func TestAppStartNonSQSActionWritesRepeatAtStart(t *testing.T) {
	t.Cleanup(models.RegisterWriteKind(models.HTTP, func(*models.Mock) (string, bool) {
		return "write", true
	}))
	t.Cleanup(models.RegisterWriteKind(models.HTTP2, func(*models.Mock) (string, bool) {
		return "write", true
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	cases := []struct {
		name    string
		rawURL  string
		headers map[string]string
		body    string
	}{
		{
			name:   "sns_publish",
			rawURL: "https://sns.us-east-1.amazonaws.com/",
			headers: map[string]string{
				"Host":          "sns.us-east-1.amazonaws.com",
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIA/20261227/us-east-1/sns/aws4_request",
			},
			body: "Action=Publish&TopicArn=arn%3Aaws%3Asns%3Aus-east-1%3A123456789012%3Aalerts&Message=boot",
		},
		{
			name:   "ses_send_email",
			rawURL: "https://email.us-east-1.amazonaws.com/",
			headers: map[string]string{
				"Host":          "email.us-east-1.amazonaws.com",
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIA/20261227/us-east-1/ses/aws4_request",
			},
			body: "Action=SendEmail&Source=ops%40example.com",
		},
		{
			name:   "cloudwatch_put_metric_data",
			rawURL: "https://monitoring.us-east-1.amazonaws.com/",
			headers: map[string]string{
				"Host":          "monitoring.us-east-1.amazonaws.com",
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIA/20261227/us-east-1/monitoring/aws4_request",
			},
			body: "Action=PutMetricData&Namespace=MyApp",
		},
		{
			name:    "app_form_action_field",
			rawURL:  "https://app.internal/forms/profile",
			headers: map[string]string{"Host": "app.internal"},
			body:    "Action=UpdateProfile&user=alice",
		},
		{
			name:    "app_chat_action_delete_message",
			rawURL:  "https://chat.internal/api/messages",
			headers: map[string]string{"Host": "chat.internal"},
			body:    "Action=DeleteMessage&message_id=42",
		},
	}

	for _, kind := range []models.Kind{models.HTTP, models.HTTP2} {
		for _, tc := range cases {
			t.Run(string(kind)+"/"+tc.name, func(t *testing.T) {
				mk := makeStartCheckHTTPMock(kind, "p0-"+tc.name, "POST", tc.rawURL, tc.headers, tc.body, 200, "<ok/>", base.Add(time.Second))
				require.Empty(t, sqsAppStartOp(mk), "non-SQS request must not match sqsAppStartOp")
				require.False(t, isSQSAppStartRefusedWrite(mk), "non-SQS request must not be refused as SQS write")

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows(wins)
				mm.SetMocksWithWindow([]*models.Mock{mk}, nil, models.BaseTime, cutoff.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, []string{mk.Name})

				// Pool-only recording (not in worker scope): call 1 and call 2
				// must both see mk in the start pool and succeed (never spent
				// after 1 use).
				pool1, _, ok := mm.OutsideTestPool(kind)
				require.True(t, ok)
				require.Equal(t, []string{mk.Name}, mockSliceNames(pool1))
				require.True(t, mm.DeleteFilteredMock(*mk), "first call at app start must succeed")

				pool2, _, ok := mm.OutsideTestPool(kind)
				require.True(t, ok)
				require.Equal(t, []string{mk.Name}, mockSliceNames(pool2))
				require.True(t, mm.DeleteFilteredMock(*mk), "second call at app start must repeat cleanly")
			})
		}
	}
}

// TestAppStartNonSQSFormActionDeleteOrSendStaysHiddenFromLaterPause (F-2)
// proves that an ordinary application form posting Action=DeleteMessage or
// Action=SendMessage to a non-SQS service is NOT treated as an SQS no-data ack,
// so a later-pause recording stays hidden at app start over HTTP/1.1 and HTTP/2.
func TestAppStartNonSQSFormActionDeleteOrSendStaysHiddenFromLaterPause(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	for _, kind := range []models.Kind{models.HTTP, models.HTTP2} {
		for _, action := range []string{"DeleteMessage", "SendMessage", "ChangeMessageVisibility"} {
			t.Run(string(kind)+"/"+action, func(t *testing.T) {
				p0 := makeStartCheckHTTPMock(kind, "p0-chat", "POST", "https://chat.example.com/api/messages",
					map[string]string{"Host": "chat.example.com"}, "Action="+action+"&id=1", 200, `{"ok":true}`, base.Add(time.Second))
				p1 := makeStartCheckHTTPMock(kind, "p1-chat", "POST", "https://chat.example.com/api/messages",
					map[string]string{"Host": "chat.example.com"}, "Action="+action+"&id=2", 200, `{"ok":true}`, cutoff.Add(6*time.Second))

				require.False(t, isAppStartNoDataAck(p1), "non-SQS app form must not pass isAppStartNoDataAck")
				require.True(t, isLaterPauseAtCutoff(p1, cutoff), "later-pause non-SQS app form must stay hidden at app start")

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows(wins)
				mm.SetMocksWithWindow([]*models.Mock{p0, p1}, nil, models.BaseTime, cutoff.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name, p1.Name})

				pool, _, ok := mm.OutsideTestPool(kind)
				require.True(t, ok)
				require.Equal(t, []string{p0.Name}, mockSliceNames(pool))
			})
		}
	}
}

// TestAppStartSQSBatchWithFailedEntriesNotTreatedAsNoDataAck (F-2) proves that
// SQS batch acks (DeleteMessageBatch, ChangeMessageVisibilityBatch) pass
// isAppStartNoDataAck only when their recorded answer has no Failed entries
// (checked for both JSON Failed arrays and XML BatchResultErrorEntry).
func TestAppStartSQSBatchWithFailedEntriesNotTreatedAsNoDataAck(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)

	for _, kind := range []models.Kind{models.HTTP, models.HTTP2} {
		t.Run(string(kind), func(t *testing.T) {
			jsonFail := makeStartCheckHTTPMock(kind, "batch-json-fail", "POST",
				"https://sqs.us-east-1.amazonaws.com/123456789012/q",
				map[string]string{"Host": "sqs.us-east-1.amazonaws.com", "X-Amz-Target": "AmazonSQS.DeleteMessageBatch"},
				`{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123456789012/q","Entries":[{"Id":"1","ReceiptHandle":"rh1"}]}`,
				200,
				`{"Successful":[],"Failed":[{"Id":"1","Code":"ReceiptHandleIsInvalid","SenderFault":true}]}`,
				cutoff.Add(6*time.Second))
			require.False(t, isAppStartNoDataAck(jsonFail), "JSON batch with Failed entry must not pass isAppStartNoDataAck")
			require.True(t, isLaterPauseAtCutoff(jsonFail, cutoff))

			jsonClean := makeStartCheckHTTPMock(kind, "batch-json-clean", "POST",
				"https://sqs.us-east-1.amazonaws.com/123456789012/q",
				map[string]string{"Host": "sqs.us-east-1.amazonaws.com", "X-Amz-Target": "AmazonSQS.DeleteMessageBatch"},
				`{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123456789012/q","Entries":[{"Id":"1","ReceiptHandle":"rh1"}]}`,
				200,
				`{"Successful":[{"Id":"1"}],"Failed":[]}`,
				cutoff.Add(6*time.Second))
			require.True(t, isAppStartNoDataAck(jsonClean), "clean JSON DeleteMessageBatch must pass isAppStartNoDataAck")
			require.False(t, isLaterPauseAtCutoff(jsonClean, cutoff))

			xmlFail := makeStartCheckHTTPMock(kind, "batch-xml-fail", "POST",
				"https://sqs.us-east-1.amazonaws.com/123456789012/q",
				map[string]string{"Host": "sqs.us-east-1.amazonaws.com"},
				"Action=ChangeMessageVisibilityBatch&ChangeMessageVisibilityBatchRequestEntry.1.Id=1",
				200,
				`<ChangeMessageVisibilityBatchResponse><ChangeMessageVisibilityBatchResult><BatchResultErrorEntry><Id>1</Id><Code>ReceiptHandleIsInvalid</Code></BatchResultErrorEntry></ChangeMessageVisibilityBatchResult></ChangeMessageVisibilityBatchResponse>`,
				cutoff.Add(6*time.Second))
			require.False(t, isAppStartNoDataAck(xmlFail), "XML batch with BatchResultErrorEntry must not pass isAppStartNoDataAck")
			require.True(t, isLaterPauseAtCutoff(xmlFail, cutoff))

			xmlClean := makeStartCheckHTTPMock(kind, "batch-xml-clean", "POST",
				"https://sqs.us-east-1.amazonaws.com/123456789012/q",
				map[string]string{"Host": "sqs.us-east-1.amazonaws.com"},
				"Action=ChangeMessageVisibilityBatch&ChangeMessageVisibilityBatchRequestEntry.1.Id=1",
				200,
				`<ChangeMessageVisibilityBatchResponse><ChangeMessageVisibilityBatchResult><ChangeMessageVisibilityBatchResultEntry><Id>1</Id></ChangeMessageVisibilityBatchResultEntry></ChangeMessageVisibilityBatchResult></ChangeMessageVisibilityBatchResponse>`,
				cutoff.Add(6*time.Second))
			require.True(t, isAppStartNoDataAck(xmlClean), "clean XML ChangeMessageVisibilityBatch must pass isAppStartNoDataAck")
			require.False(t, isLaterPauseAtCutoff(xmlClean, cutoff))
		})
	}
}

// TestAppStartLaterPauseSendMessageStaysHiddenWhileStartRepeatsOwn (F-4) proves
// that a later pause's SendMessage / SendMessageBatch stays hidden at app start
// while the start repeats its own equal SendMessage receipt (never leaking
// Pause 1's MessageId into app start).
func TestAppStartLaterPauseSendMessageStaysHiddenWhileStartRepeatsOwn(t *testing.T) {
	t.Cleanup(models.RegisterWriteKind(models.HTTP, func(*models.Mock) (string, bool) {
		return "write", true
	}))
	t.Cleanup(models.RegisterWriteKind(models.HTTP2, func(*models.Mock) (string, bool) {
		return "write", true
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	sendCases := []struct {
		name    string
		hdr     map[string]string
		reqBody string
		resp1   string
		resp2   string
	}{
		{
			name:    "json_send_message",
			hdr:     map[string]string{"Host": "sqs.us-east-1.amazonaws.com", "X-Amz-Target": "AmazonSQS.SendMessage"},
			reqBody: `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123456789012/orders","MessageBody":"hello"}`,
			resp1:   `{"MessageId":"msg-start-1"}`,
			resp2:   `{"MessageId":"msg-later-2"}`,
		},
		{
			name:    "xml_send_message_batch",
			hdr:     map[string]string{"Host": "sqs.us-east-1.amazonaws.com"},
			reqBody: "Action=SendMessageBatch&SendMessageBatchRequestEntry.1.Id=1&SendMessageBatchRequestEntry.1.MessageBody=hello",
			resp1:   `<SendMessageBatchResponse><SendMessageBatchResult><SendMessageBatchResultEntry><Id>1</Id><MessageId>msg-start-1</MessageId></SendMessageBatchResultEntry></SendMessageBatchResult></SendMessageBatchResponse>`,
			resp2:   `<SendMessageBatchResponse><SendMessageBatchResult><SendMessageBatchResultEntry><Id>1</Id><MessageId>msg-later-2</MessageId></SendMessageBatchResultEntry></SendMessageBatchResult></SendMessageBatchResponse>`,
		},
	}

	for _, kind := range []models.Kind{models.HTTP, models.HTTP2} {
		for _, tc := range sendCases {
			t.Run(string(kind)+"/"+tc.name, func(t *testing.T) {
				s1 := makeStartCheckHTTPMock(kind, "sqs-send-start", "POST", "https://sqs.us-east-1.amazonaws.com/123456789012/orders",
					tc.hdr, tc.reqBody, 200, tc.resp1, base.Add(time.Second))
				p2 := makeStartCheckHTTPMock(kind, "sqs-send-pause1", "POST", "https://sqs.us-east-1.amazonaws.com/123456789012/orders",
					tc.hdr, tc.reqBody, 200, tc.resp2, cutoff.Add(6*time.Second))

				require.False(t, isAppStartNoDataAck(p2), "SendMessage/SendMessageBatch carries MessageId and must stay hidden from later pauses")
				require.False(t, isSQSAppStartRefusedWrite(s1), "Pause 0 SendMessage/SendMessageBatch must repeat on extra calls")
				require.True(t, isLaterPauseAtCutoff(p2, cutoff), "later-pause SendMessage/SendMessageBatch must be hidden at app start")

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows(wins)
				mm.SetMocksWithWindow([]*models.Mock{s1, p2}, nil, models.BaseTime, cutoff.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, []string{s1.Name, p2.Name})

				// At app start, only Pause 0's S1 is visible; P2 is hidden and refused.
				pool1, _, ok := mm.OutsideTestPool(kind)
				require.True(t, ok)
				require.Equal(t, []string{s1.Name}, mockSliceNames(pool1))
				require.True(t, mm.DeleteFilteredMock(*s1), "first start send serves S1")

				pool2, _, ok := mm.OutsideTestPool(kind)
				require.True(t, ok)
				require.Equal(t, []string{s1.Name}, mockSliceNames(pool2))
				require.True(t, mm.DeleteFilteredMock(*s1), "extra start send repeats S1")
				require.False(t, mm.DeleteFilteredMock(*p2), "later-pause send P2 must be refused at app start")

				// After Test 1 closes, Pause 1 sees and serves its own P2.
				mm.ServeExactTest("test-1", nil)
				mm.ServeExactPool(models.PoolKeyNone, []string{s1.Name, p2.Name})
				require.True(t, mm.DeleteFilteredMock(*p2), "Pause 1 must serve its own P2")
			})
		}
	}
}

// TestAppStartLaterPauseCutoffFastTimeCheckBeforeSQSBodyScan (F-5) proves that
// pre-cutoff HTTP mocks exit on the cheap timestamp check with zero heap
// allocations (never running url.ParseQuery or scanning Action= in body/URL).
func TestAppStartLaterPauseCutoffFastTimeCheckBeforeSQSBodyScan(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	preCutoff := makeStartCheckHTTPMock(
		models.HTTP,
		"p0-query-action",
		"POST",
		"https://sqs.us-east-1.amazonaws.com/123456789012/q?Action=DeleteMessage&ReceiptHandle=rh-0",
		map[string]string{"Host": "sqs.us-east-1.amazonaws.com"},
		"Action=DeleteMessage&ReceiptHandle=rh-0&Extra=1",
		200,
		"<DeleteMessageResponse/>",
		base.Add(time.Second),
	)

	allocs := testing.AllocsPerRun(200, func() {
		if isLaterPauseAtCutoffFast(preCutoff, cutoff, false, false, false) {
			t.Fatal("pre-cutoff mock must not be hidden")
		}
	})
	require.Zero(t, allocs, "pre-cutoff HTTP mock must exit on timestamp check before scanning body/URL (0 allocs)")
}
