package models

import (
	"context"
	"strconv"
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

func sqsJSONMock(name, target string, status int, respBody string) *Mock {
	m := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":     "HTTP_CLIENT",
				"lifetime": MetadataLifetimePerTest,
			},
			HTTPReq: &HTTPReq{
				Method: Method("POST"),
				URL:    "/000000000000/localstack-queue/",
				Header: map[string]string{
					"Content-Type": "application/x-amz-json-1.0",
					"X-Amz-Target": target,
				},
				Body: `{"MaxNumberOfMessages":10,"QueueUrl":"http://sqs/q","WaitTimeSeconds":4}`,
			},
			HTTPResp: &HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/x-amz-json-1.0"},
				Body:       respBody,
			},
		},
	}
	m.DeriveLifetime()
	return m
}

func sqsXMLMock(name, reqURL, contentType, reqBody string, status int, respBody string) *Mock {
	hdr := map[string]string{}
	if contentType != "" {
		hdr["Content-Type"] = contentType
	}
	m := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":     "HTTP_CLIENT",
				"lifetime": MetadataLifetimePerTest,
			},
			HTTPReq: &HTTPReq{
				Method: Method("POST"),
				URL:    reqURL,
				Header: hdr,
				Body:   reqBody,
			},
			HTTPResp: &HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "text/xml"},
				Body:       respBody,
			},
		},
	}
	m.DeriveLifetime()
	return m
}

func kafkaFetchMock(name string, apiKey int, respJSON string) *Mock {
	m := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    KAFKA,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericRequests: []Payload{
				{Message: []OutputBinary{{Data: `{"header":{"apiKey":` + strconv.Itoa(apiKey) + `,"apiVersion":11,"correlationId":4}}`}}},
			},
			GenericResponses: []Payload{
				{Message: []OutputBinary{{Data: respJSON}}},
			},
		},
	}
	m.DeriveLifetime()
	return m
}

func TestIsMessageDelivery_SQS(t *testing.T) {
	xmlWithMsg := `<?xml version='1.0' encoding='utf-8'?>
<ReceiveMessageResponse xmlns="http://queue.amazonaws.com/doc/2012-11-05/"><ReceiveMessageResult><Message><MessageId>m-1</MessageId><Body>Test message 1</Body></Message></ReceiveMessageResult><ResponseMetadata><RequestId>r1</RequestId></ResponseMetadata></ReceiveMessageResponse>`
	xmlEmpty := `<?xml version='1.0' encoding='utf-8'?>
<ReceiveMessageResponse xmlns="http://queue.amazonaws.com/doc/2012-11-05/"><ReceiveMessageResult /><ResponseMetadata><RequestId>r2</RequestId></ResponseMetadata></ReceiveMessageResponse>`

	cases := []struct {
		name string
		mock *Mock
		want bool
	}{
		{
			name: "SQS JSON ReceiveMessage with messages",
			mock: sqsJSONMock("sqs-json-msg", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"MessageId":"1","Body":"Test message 1"}]}`),
			want: true,
		},
		{
			name: "SQS JSON ReceiveMessage lowercase header",
			mock: func() *Mock {
				m := sqsJSONMock("sqs-json-lc", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"hi"}]}`)
				delete(m.Spec.HTTPReq.Header, "X-Amz-Target")
				m.Spec.HTTPReq.Header["x-amz-target"] = " AmazonSQS.ReceiveMessage "
				return m
			}(),
			want: true,
		},
		{
			name: "SQS JSON ReceiveMessage empty object",
			mock: sqsJSONMock("sqs-json-empty", "AmazonSQS.ReceiveMessage", 200, `{}`),
			want: false,
		},
		{
			name: "SQS JSON ReceiveMessage empty array",
			mock: sqsJSONMock("sqs-json-empty-arr", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[]}`),
			want: false,
		},
		{
			name: "SQS JSON ReceiveMessage null Messages",
			mock: sqsJSONMock("sqs-json-null", "AmazonSQS.ReceiveMessage", 200, `{"Messages":null}`),
			want: false,
		},
		{
			name: "SQS JSON ReceiveMessage 500 error",
			mock: sqsJSONMock("sqs-json-err", "AmazonSQS.ReceiveMessage", 500, `{"Messages":[{"Body":"err"}]}`),
			want: false,
		},
		{
			name: "SQS JSON DeleteMessage is not delivery",
			mock: sqsJSONMock("sqs-del", "AmazonSQS.DeleteMessage", 200, `{}`),
			want: false,
		},
		{
			name: "SQS JSON SendMessage is not delivery",
			mock: sqsJSONMock("sqs-send", "AmazonSQS.SendMessage", 200, `{"MessageId":"1"}`),
			want: false,
		},
		{
			name: "SQS Query form body ReceiveMessage with XML Message",
			mock: sqsXMLMock("sqs-xml-msg", "/", "application/x-www-form-urlencoded; charset=utf-8", "Action=ReceiveMessage&MaxNumberOfMessages=10&WaitTimeSeconds=4", 200, xmlWithMsg),
			want: true,
		},
		{
			name: "SQS Query form body ReceiveMessage empty XML",
			mock: sqsXMLMock("sqs-xml-empty", "/", "application/x-www-form-urlencoded; charset=utf-8", "Action=ReceiveMessage&MaxNumberOfMessages=10&WaitTimeSeconds=4", 200, xmlEmpty),
			want: false,
		},
		{
			name: "SQS Query URL param ReceiveMessage with XML Message",
			mock: sqsXMLMock("sqs-url-msg", "/000000000000/q?Action=ReceiveMessage&Version=2012-11-05", "", "", 200, xmlWithMsg),
			want: true,
		},
		{
			name: "SQS Query DeleteMessage is not delivery",
			mock: sqsXMLMock("sqs-xml-del", "/", "application/x-www-form-urlencoded", "Action=DeleteMessage&ReceiptHandle=abc", 200, xmlWithMsg),
			want: false,
		},
		{
			name: "Non-SQS HTTP returning Messages JSON is not delivery",
			mock: sqsJSONMock("plain-http", "", 200, `{"Messages":[{"Body":"chat"}]}`),
			want: false,
		},
		{
			name: "HTTP2 SQS ReceiveMessage with messages",
			mock: func() *Mock {
				m := &Mock{
					Name: "h2-sqs",
					Kind: HTTP2,
					Spec: MockSpec{
						Metadata: map[string]string{"type": "HTTP2_CLIENT", "lifetime": MetadataLifetimePerTest},
						HTTP2Req: &HTTP2Req{
							Method:  Method("POST"),
							URL:     "/000000000000/q",
							Headers: map[string]string{"x-amz-target": "AmazonSQS.ReceiveMessage"},
						},
						HTTP2Resp: &HTTP2Resp{
							StatusCode: 200,
							Body:       `{"Messages":[{"MessageId":"h2-1","Body":"hello"}]}`,
						},
					},
				}
				m.DeriveLifetime()
				return m
			}(),
			want: true,
		},
		{
			name: "HTTP2 SQS ReceiveMessage empty",
			mock: func() *Mock {
				m := &Mock{
					Name: "h2-sqs-empty",
					Kind: HTTP2,
					Spec: MockSpec{
						Metadata: map[string]string{"type": "HTTP2_CLIENT", "lifetime": MetadataLifetimePerTest},
						HTTP2Req: &HTTP2Req{
							Method:  Method("POST"),
							URL:     "/000000000000/q",
							Headers: map[string]string{"x-amz-target": "AmazonSQS.ReceiveMessage"},
						},
						HTTP2Resp: &HTTP2Resp{StatusCode: 200, Body: `{}`},
					},
				}
				m.DeriveLifetime()
				return m
			}(),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMessageDelivery(tc.mock); got != tc.want {
				t.Fatalf("IsMessageDelivery(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestIsMessageDelivery_Kafka(t *testing.T) {
	cases := []struct {
		name string
		mock *Mock
		want bool
	}{
		{
			name: "Kafka Fetch with recordBatches records",
			mock: kafkaFetchMock("kf-batches", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"recordBatches":[{"records":[{"key":"k1","value":"v1"}]}]}]}]}}`),
			want: true,
		},
		{
			name: "Kafka Fetch with rawRecords",
			mock: kafkaFetchMock("kf-raw", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`),
			want: true,
		},
		{
			name: "Kafka Fetch empty partitions",
			mock: kafkaFetchMock("kf-empty", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"recordBatches":[]}]}]}}`),
			want: false,
		},
		{
			name: "Kafka Fetch empty batch records",
			mock: kafkaFetchMock("kf-empty-rec", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"recordBatches":[{"records":[]}]}]}]}}`),
			want: false,
		},
		{
			name: "Kafka Fetch partition error",
			mock: kafkaFetchMock("kf-part-err", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":6,"rawRecords":"AAAA"}]}]}}`),
			want: false,
		},
		{
			name: "Kafka Fetch top-level error",
			mock: kafkaFetchMock("kf-top-err", 1, `{"body":{"errorCode":15,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`),
			want: false,
		},
		{
			name: "Kafka Produce apiKey 0 is not delivery",
			mock: kafkaFetchMock("kf-produce", 0, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`),
			want: false,
		},
		{
			name: "Kafka Metadata apiKey 3 is not delivery",
			mock: kafkaFetchMock("kf-meta", 3, `{"body":{"errorCode":0}}`),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMessageDelivery(tc.mock); got != tc.want {
				t.Fatalf("IsMessageDelivery(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	t.Run("Kafka Fetch opaque body respects RegisterIdleAnswer", func(t *testing.T) {
		unreg := RegisterIdleAnswer(KAFKA, func(m *Mock) bool {
			return m.Name == "kf-opaque-idle"
		})
		defer unreg()

		idle := kafkaFetchMock("kf-opaque-idle", 1, `{"body":{"rawBodyB64":"AAAA"}}`)
		nonIdle := kafkaFetchMock("kf-opaque-msg", 1, `{"body":{"rawBodyB64":"AQID"}}`)
		if IsMessageDelivery(idle) {
			t.Fatal("idle opaque Kafka Fetch must not be classified as a message delivery")
		}
		if !IsMessageDelivery(nonIdle) {
			t.Fatal("non-idle opaque Kafka Fetch must be classified as a message delivery")
		}
	})
}

func TestIsMessageDelivery_ExclusionsAndOnDiskAndSpilled(t *testing.T) {
	if IsMessageDelivery(nil) {
		t.Fatal("nil mock must return false")
	}

	sess := sqsJSONMock("sess-sqs", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"x"}]}`)
	sess.TestModeInfo.Lifetime = LifetimeSession
	if IsMessageDelivery(sess) {
		t.Fatal("session-lifetime mock must return false")
	}

	undeliv := sqsJSONMock("undeliv-sqs", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"x"}]}`)
	undeliv.Spec.Metadata["undelivered"] = "true"
	if IsMessageDelivery(undeliv) {
		t.Fatal("undelivered mock must return false")
	}

	phase := sqsJSONMock("phase-sqs", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"x"}]}`)
	delete(phase.Spec.Metadata, MetadataLifetimeKey)
	phase.Spec.Metadata["type"] = "connection"
	if !phase.IsProtocolPhase() || IsMessageDelivery(phase) {
		t.Fatal("protocol-phase mock must return false")
	}

	connFail := &Mock{Name: "cf", Kind: ConnectionFailure}
	connFail.DeriveLifetime()
	if IsMessageDelivery(connFail) {
		t.Fatal("window-bound ConnectionFailure mock must return false")
	}

	// Spilled response preserved via MarkMessageDelivery.
	spilled := sqsJSONMock("spilled-sqs", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"x"}]}`)
	spilled.MarkMessageDelivery()
	spilled.Spec.HTTPResp = nil
	if !IsMessageDelivery(spilled) {
		t.Fatal("spilled mock marked via MarkMessageDelivery must return true even with nil HTTPResp")
	}

	// LeavePayloadOnDisk + IndexEntryFrom preservation (built-in and custom hook).
	unreg := RegisterMessageDelivery(REDIS, func(m *Mock) bool {
		return m.Spec.Metadata["customDelivery"] == "true"
	})
	defer unreg()

	src := noopDeliveryPayloadSource{}
	onDiskSQS := sqsJSONMock("ondisk-sqs", "AmazonSQS.ReceiveMessage", 200, `{"Messages":[{"Body":"x"}]}`)
	onDiskSQS.LeavePayloadOnDisk(src, PayloadAt{Name: onDiskSQS.Name})
	if !IsMessageDelivery(onDiskSQS) {
		t.Fatal("on-disk SQS delivery must preserve IsMessageDelivery=true after LeavePayloadOnDisk")
	}
	if !IsMessageDelivery(onDiskSQS.IndexEntryFrom(src)) {
		t.Fatal("IndexEntryFrom copy of SQS delivery must preserve IsMessageDelivery=true")
	}

	onDiskEmpty := sqsJSONMock("ondisk-empty", "AmazonSQS.ReceiveMessage", 200, `{}`)
	onDiskEmpty.LeavePayloadOnDisk(src, PayloadAt{Name: onDiskEmpty.Name})
	if IsMessageDelivery(onDiskEmpty) {
		t.Fatal("on-disk empty SQS poll must remain IsMessageDelivery=false")
	}

	onDiskCustom := &Mock{
		Name: "ondisk-custom",
		Kind: REDIS,
		Spec: MockSpec{Metadata: map[string]string{"type": "mocks", "customDelivery": "true"}},
	}
	onDiskCustom.DeriveLifetime()
	onDiskCustom.LeavePayloadOnDisk(src, PayloadAt{Name: onDiskCustom.Name})
	if !IsMessageDelivery(onDiskCustom) {
		t.Fatal("on-disk registered custom delivery must preserve IsMessageDelivery=true")
	}

	// DeriveLifetime caches both delivery=true and delivery=false so hot consume
	// paths never re-parse large Kafka/SQS payloads.
	cachedYes := kafkaFetchMock("kf-cached-yes", 1, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`)
	cachedYes.Spec.GenericRequests[0].Message[0].Data = "not-json"
	cachedYes.Spec.GenericResponses[0].Message[0].Data = "not-json"
	if !IsMessageDelivery(cachedYes) {
		t.Fatal("DeriveLifetime must cache delivery=true without re-parsing Kafka payloads")
	}
	cachedNo := kafkaFetchMock("kf-cached-no", 0, `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`)
	// Corrupt into a Fetch delivery after DeriveLifetime; cached deliveryNo must hold.
	cachedNo.Spec.GenericRequests[0].Message[0].Data = `{"header":{"apiKey":1,"apiVersion":11}}`
	if IsMessageDelivery(cachedNo) {
		t.Fatal("DeriveLifetime must cache delivery=false without re-parsing Kafka payloads")
	}

	// Gob-streamed mocks arrive on the agent with LifetimeDerived already true
	// while unexported messageDeliveryState starts at deliveryUnknown.
	// DeriveLifetime must still populate the cache on that short-circuit path.
	preDerivedYes := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "kf-prederived-yes",
		Kind:    KAFKA,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericRequests: []Payload{
				{Message: []OutputBinary{{Data: `{"header":{"apiKey":1,"apiVersion":11,"correlationId":4}}`}}},
			},
			GenericResponses: []Payload{
				{Message: []OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`}}},
			},
		},
		TestModeInfo: TestModeInfo{IsFiltered: true, Lifetime: LifetimePerTest, LifetimeDerived: true},
	}
	preDerivedYes.DeriveLifetime()
	preDerivedYes.Spec.GenericRequests[0].Message[0].Data = "not-json"
	preDerivedYes.Spec.GenericResponses[0].Message[0].Data = "not-json"
	if !IsMessageDelivery(preDerivedYes) {
		t.Fatal("DeriveLifetime with LifetimeDerived=true must cache delivery=true without re-parsing Kafka payloads")
	}

	preDerivedNo := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "kf-prederived-no",
		Kind:    KAFKA,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericRequests: []Payload{
				{Message: []OutputBinary{{Data: `{"header":{"apiKey":0,"apiVersion":11,"correlationId":4}}`}}},
			},
			GenericResponses: []Payload{
				{Message: []OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"name":"orders","partitions":[{"partitionIndex":0,"errorCode":0,"rawRecords":"AAAA"}]}]}}`}}},
			},
		},
		TestModeInfo: TestModeInfo{IsFiltered: true, Lifetime: LifetimePerTest, LifetimeDerived: true},
	}
	preDerivedNo.DeriveLifetime()
	preDerivedNo.Spec.GenericRequests[0].Message[0].Data = `{"header":{"apiKey":1,"apiVersion":11,"correlationId":4}}`
	if IsMessageDelivery(preDerivedNo) {
		t.Fatal("DeriveLifetime with LifetimeDerived=true must cache delivery=false without re-parsing Kafka payloads")
	}
}

type noopDeliveryPayloadSource struct{}

func (noopDeliveryPayloadSource) LoadPayload(context.Context, PayloadAt) (*Mock, error) {
	return nil, ErrPayloadFileReplaced
}
func (noopDeliveryPayloadSource) SetPayloadMutator(PayloadMutator) {}
func (noopDeliveryPayloadSource) PayloadMutator() PayloadMutator   { return nil }

func mysqlQueryDeliveryMock(name, query string) *Mock {
	return mysqlQueryMockWithResp(name, query, mysqlTextRowResp(true))
}

func mysqlExecDeliveryMock(name, storedQuery string, byValue bool) *Mock {
	return mysqlExecMockWithResp(name, storedQuery, byValue, mysqlBinaryRowResp(true))
}

func TestIsMessageDelivery_MySQLSkipLocked(t *testing.T) {
	cases := []struct {
		name string
		mock *Mock
		want bool
	}{
		{
			name: "COM_QUERY FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-for-upd", "SELECT id, payload FROM jobs WHERE status = 'pending' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY FOR SHARE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-for-share", "SELECT id FROM jobs WHERE status = 'pending' LIMIT 1 FOR SHARE SKIP LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY lowercase FOR UPDATE OF tbl SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-of-tbl", "select id from jobs for update of jobs skip locked"),
			want: true,
		},
		{
			name: "COM_QUERY FOR SHARE OF qualified tables SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-of-multi", "SELECT j.id FROM db.jobs j JOIN tasks t ON t.job_id = j.id FOR SHARE OF db.jobs, `tasks` SKIP LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY multiline with block and dash comments inside locking clause",
			mock: mysqlQueryDeliveryMock("my-comments", "SELECT id\nFROM jobs\nFOR /* lock */ UPDATE -- row lock\nSKIP /* non-blocking */ LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY hash comment inside locking clause",
			mock: mysqlQueryDeliveryMock("my-hash-comment", "SELECT id FROM jobs FOR UPDATE # hash comment\nSKIP LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY executable comment SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-exec-comment", "SELECT id FROM jobs FOR UPDATE /*!80001 SKIP LOCKED */"),
			want: true,
		},
		{
			name: "COM_QUERY MariaDB LOCK IN SHARE MODE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-mariadb-share", "SELECT id FROM jobs LIMIT 1 LOCK IN SHARE MODE SKIP LOCKED"),
			want: true,
		},
		{
			name: "COM_QUERY CTE with FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-cte", "WITH next_job AS (SELECT id FROM jobs WHERE status='new' LIMIT 1 FOR UPDATE SKIP LOCKED) SELECT * FROM next_job"),
			want: true,
		},
		{
			name: "COM_QUERY subquery with FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-subq", "DELETE FROM jobs WHERE id IN (SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED)"),
			want: true,
		},
		{
			name: "COM_QUERY escaped backslash before closing quote then FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-esc-bs", `SELECT '\\' FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED`),
			want: true,
		},
		{
			name: "COM_QUERY LegacyQuery fallback FOR UPDATE SKIP LOCKED",
			mock: func() *Mock {
				m := &Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    "my-legacy",
					Kind:    MySQL,
					Spec: MockSpec{
						Metadata: map[string]string{
							"type":             "mocks",
							"requestOperation": "COM_QUERY",
							"lifetime":         MetadataLifetimePerTest,
						},
						MySQLRequests: []mysql.Request{
							{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
									Message: &mysql.QueryPacket{LegacyQuery: "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED"},
								},
							},
						},
						MySQLResponses: mysqlTextRowResp(true),
					},
				}
				m.DeriveLifetime()
				return m
			}(),
			want: true,
		},
		{
			name: "COM_STMT_EXECUTE pointer FOR UPDATE SKIP LOCKED",
			mock: mysqlExecDeliveryMock("my-exec-upd", "SELECT id FROM jobs WHERE queue = ? LIMIT 1 FOR UPDATE SKIP LOCKED", false),
			want: true,
		},
		{
			name: "COM_STMT_EXECUTE pointer FOR SHARE SKIP LOCKED",
			mock: mysqlExecDeliveryMock("my-exec-share", "SELECT id FROM jobs WHERE queue = ? LIMIT 1 FOR SHARE SKIP LOCKED", false),
			want: true,
		},
		{
			name: "COM_STMT_EXECUTE value FOR UPDATE SKIP LOCKED",
			mock: mysqlExecDeliveryMock("my-exec-val", "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED", true),
			want: true,
		},
		// Negative cases
		{
			name: "plain SELECT without locking clause",
			mock: mysqlQueryDeliveryMock("my-plain-select", "SELECT id FROM jobs WHERE status = 'pending' LIMIT 1"),
			want: false,
		},
		{
			name: "plain FOR UPDATE without SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-plain-for-upd", "SELECT id FROM jobs WHERE id = 1 FOR UPDATE"),
			want: false,
		},
		{
			name: "plain FOR SHARE without SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-plain-for-share", "SELECT id FROM jobs WHERE id = 1 FOR SHARE"),
			want: false,
		},
		{
			name: "FOR UPDATE NOWAIT is not SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-nowait", "SELECT id FROM jobs WHERE id = 1 FOR UPDATE NOWAIT"),
			want: false,
		},
		{
			name: "LOCK IN SHARE MODE without SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-lock-share-mode", "SELECT id FROM jobs WHERE id = 1 LOCK IN SHARE MODE"),
			want: false,
		},
		{
			name: "single-quoted string literal containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-str-single", "SELECT 'FOR UPDATE SKIP LOCKED' FROM jobs"),
			want: false,
		},
		{
			name: "escaped single-quoted string literal containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-str-escaped", `SELECT 'it\'s FOR UPDATE SKIP LOCKED' FROM jobs`),
			want: false,
		},
		{
			name: "double-quoted string literal containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-str-double", `SELECT "FOR UPDATE SKIP LOCKED" FROM jobs`),
			want: false,
		},
		{
			name: "backtick identifier containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-backtick", "SELECT `FOR UPDATE SKIP LOCKED` FROM jobs"),
			want: false,
		},
		{
			name: "block comment containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-blk-comment", "SELECT id FROM jobs /* FOR UPDATE SKIP LOCKED */"),
			want: false,
		},
		{
			name: "dash line comment containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-dash-comment", "SELECT id FROM jobs -- FOR UPDATE SKIP LOCKED"),
			want: false,
		},
		{
			name: "hash line comment containing FOR UPDATE SKIP LOCKED",
			mock: mysqlQueryDeliveryMock("my-hash-only", "SELECT id FROM jobs # FOR UPDATE SKIP LOCKED"),
			want: false,
		},
		{
			name: "identifier skip_locked with plain FOR UPDATE",
			mock: mysqlQueryDeliveryMock("my-ident-skip", "SELECT skip_locked FROM jobs FOR UPDATE"),
			want: false,
		},
		{
			name: "semicolon separates FOR UPDATE from SKIP LOCKED identifiers",
			mock: mysqlQueryDeliveryMock("my-semi", "SELECT id FROM jobs FOR UPDATE; SELECT skip, locked FROM t"),
			want: false,
		},
		{
			name: "COM_STMT_PREPARE with FOR UPDATE SKIP LOCKED is not delivery",
			mock: func() *Mock {
				m := &Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    "my-prepare",
					Kind:    MySQL,
					Spec: MockSpec{
						Metadata: map[string]string{
							"type":             "mocks",
							"requestOperation": "COM_STMT_PREPARE",
							"lifetime":         MetadataLifetimePerTest,
						},
						MySQLRequests: []mysql.Request{
							{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE"},
									Message: &mysql.StmtPreparePacket{Query: "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED"},
								},
							},
						},
					},
				}
				m.DeriveLifetime()
				return m
			}(),
			want: false,
		},
		{
			name: "COM_STMT_EXECUTE plain SELECT is not delivery",
			mock: mysqlExecDeliveryMock("my-exec-plain", "SELECT id FROM jobs WHERE id = ?", false),
			want: false,
		},
		{
			name: "COM_STMT_EXECUTE without stored query is not delivery",
			mock: mysqlExecDeliveryMock("my-exec-empty", "", false),
			want: false,
		},
		{
			name: "LifetimeSession MySQL SKIP LOCKED is not delivery",
			mock: func() *Mock {
				m := mysqlQueryDeliveryMock("my-session", "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED")
				m.TestModeInfo.Lifetime = LifetimeSession
				return m
			}(),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMessageDelivery(tc.mock); got != tc.want {
				t.Fatalf("IsMessageDelivery(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// On-disk / IndexEntryFrom must preserve MySQL SKIP LOCKED delivery flag.
	src := noopDeliveryPayloadSource{}
	onDiskYes := mysqlQueryDeliveryMock("my-ondisk-yes", "SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED")
	onDiskYes.LeavePayloadOnDisk(src, PayloadAt{Name: onDiskYes.Name})
	if !IsMessageDelivery(onDiskYes) {
		t.Fatal("on-disk MySQL SKIP LOCKED delivery must preserve IsMessageDelivery=true after LeavePayloadOnDisk")
	}
	if !IsMessageDelivery(onDiskYes.IndexEntryFrom(src)) {
		t.Fatal("IndexEntryFrom copy of MySQL SKIP LOCKED delivery must preserve IsMessageDelivery=true")
	}
	onDiskNo := mysqlQueryDeliveryMock("my-ondisk-no", "SELECT id FROM jobs LIMIT 1")
	onDiskNo.LeavePayloadOnDisk(src, PayloadAt{Name: onDiskNo.Name})
	if IsMessageDelivery(onDiskNo) {
		t.Fatal("on-disk plain MySQL SELECT must remain IsMessageDelivery=false")
	}
}

func mysqlQueryMockWithResp(name, query string, resps []mysql.Response) *Mock {
	m := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    MySQL,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":             "mocks",
				"requestOperation": "COM_QUERY",
				"lifetime":         MetadataLifetimePerTest,
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Query: query},
					},
				},
			},
			MySQLResponses: resps,
		},
	}
	m.DeriveLifetime()
	return m
}

func mysqlExecMockWithResp(name, storedQuery string, byValue bool, resps []mysql.Response) *Mock {
	var msg any = &mysql.StmtExecutePacket{StatementID: 1}
	if byValue {
		msg = mysql.StmtExecutePacket{StatementID: 1}
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
			Message: msg,
		},
	}
	if storedQuery != "" {
		req.SetStoredQuery(storedQuery)
	}
	m := &Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    MySQL,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":             "mocks",
				"requestOperation": "COM_STMT_EXECUTE",
				"lifetime":         MetadataLifetimePerTest,
			},
			MySQLRequests:  []mysql.Request{req},
			MySQLResponses: resps,
		},
	}
	m.DeriveLifetime()
	return m
}

func mysqlTextRowResp(withRow bool) []mysql.Response {
	rs := &mysql.TextResultSet{
		ColumnCount: 1,
		Columns:     []*mysql.ColumnDefinition41{{Name: "id"}},
	}
	if withRow {
		rs.Rows = []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}}
	}
	return []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "TextResultSet"},
			Message: rs,
		},
	}}
}

func mysqlBinaryRowResp(withRow bool) []mysql.Response {
	rs := &mysql.BinaryProtocolResultSet{
		ColumnCount: 1,
		Columns:     []*mysql.ColumnDefinition41{{Name: "id"}},
	}
	if withRow {
		rs.Rows = []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}}
	}
	return []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
			Message: rs,
		},
	}}
}

func mysqlOKResp(affected uint64) []mysql.Response {
	return []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "OK"},
			Message: &mysql.OKPacket{AffectedRows: affected},
		},
	}}
}

func mysqlERRResp() []mysql.Response {
	return []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "ERR"},
			Message: &mysql.ERRPacket{ErrorCode: 1213, ErrorMessage: "deadlock"},
		},
	}}
}

func TestIsMessageDelivery_MySQLSkipLockedResponsePayload(t *testing.T) {
	const solidQueueSQL = "SELECT id FROM solid_queue_ready_executions ORDER BY id LIMIT 3 FOR UPDATE SKIP LOCKED"
	const deleteSkipSQL = "DELETE FROM jobs WHERE id IN (SELECT id FROM jobs LIMIT 1 FOR UPDATE SKIP LOCKED)"

	cases := []struct {
		name string
		mock *Mock
		want bool
	}{
		{
			name: "COM_QUERY empty TextResultSet is idle poll (not delivery)",
			mock: mysqlQueryMockWithResp("my-empty-text", solidQueueSQL, mysqlTextRowResp(false)),
			want: false,
		},
		{
			name: "COM_QUERY 1-row TextResultSet is delivery",
			mock: mysqlQueryMockWithResp("my-1row-text", solidQueueSQL, mysqlTextRowResp(true)),
			want: true,
		},
		{
			name: "COM_QUERY value TextResultSet 1-row is delivery",
			mock: mysqlQueryMockWithResp("my-1row-text-val", solidQueueSQL, []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "TextResultSet"},
					Message: mysql.TextResultSet{
						ColumnCount: 1,
						Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "1"}}}},
					},
				},
			}}),
			want: true,
		},
		{
			name: "COM_STMT_EXECUTE empty BinaryProtocolResultSet is idle poll (not delivery)",
			mock: mysqlExecMockWithResp("my-empty-bin", solidQueueSQL, false, mysqlBinaryRowResp(false)),
			want: false,
		},
		{
			name: "COM_STMT_EXECUTE 1-row BinaryProtocolResultSet is delivery",
			mock: mysqlExecMockWithResp("my-1row-bin", solidQueueSQL, false, mysqlBinaryRowResp(true)),
			want: true,
		},
		{
			name: "COM_STMT_EXECUTE value BinaryProtocolResultSet 1-row is delivery",
			mock: mysqlExecMockWithResp("my-1row-bin-val", solidQueueSQL, true, []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
					Message: mysql.BinaryProtocolResultSet{
						ColumnCount: 1,
						Rows:        []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "1"}}}},
					},
				},
			}}),
			want: true,
		},
		{
			name: "COM_QUERY DELETE SKIP LOCKED OKPacket AffectedRows 0 is not delivery",
			mock: mysqlQueryMockWithResp("my-ok-0", deleteSkipSQL, mysqlOKResp(0)),
			want: false,
		},
		{
			name: "COM_QUERY DELETE SKIP LOCKED OKPacket AffectedRows 1 is delivery",
			mock: mysqlQueryMockWithResp("my-ok-1", deleteSkipSQL, mysqlOKResp(1)),
			want: true,
		},
		{
			name: "COM_QUERY DELETE SKIP LOCKED value OKPacket AffectedRows 2 is delivery",
			mock: mysqlQueryMockWithResp("my-ok-val", deleteSkipSQL, []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: mysql.OKPacket{AffectedRows: 2},
				},
			}}),
			want: true,
		},
		{
			name: "COM_QUERY SKIP LOCKED ERRPacket is not delivery",
			mock: mysqlQueryMockWithResp("my-err", solidQueueSQL, mysqlERRResp()),
			want: false,
		},
		{
			name: "COM_QUERY SKIP LOCKED empty MySQLResponses is not delivery",
			mock: mysqlQueryMockWithResp("my-no-resp", solidQueueSQL, nil),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMessageDelivery(tc.mock); got != tc.want {
				t.Fatalf("IsMessageDelivery(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// Negative result must be cached at DeriveLifetime and preserved on disk.
	src := noopDeliveryPayloadSource{}
	emptyOnDisk := mysqlQueryMockWithResp("my-empty-ondisk", solidQueueSQL, mysqlTextRowResp(false))
	emptyOnDisk.LeavePayloadOnDisk(src, PayloadAt{Name: emptyOnDisk.Name})
	if IsMessageDelivery(emptyOnDisk) {
		t.Fatal("on-disk empty MySQL SKIP LOCKED poll must remain IsMessageDelivery=false")
	}
	if IsMessageDelivery(emptyOnDisk.IndexEntryFrom(src)) {
		t.Fatal("IndexEntryFrom copy of empty MySQL SKIP LOCKED poll must remain IsMessageDelivery=false")
	}

	// Ordinary MySQL mock must cache deliveryNo so later mutation does not re-scan SQL.
	plainCached := mysqlQueryMockWithResp("my-plain-cached", "INSERT INTO logs VALUES (1)", mysqlOKResp(1))
	plainCached.Spec.MySQLRequests[0].Message = &mysql.QueryPacket{Query: solidQueueSQL}
	plainCached.Spec.MySQLResponses = mysqlTextRowResp(true)
	if IsMessageDelivery(plainCached) {
		t.Fatal("DeriveLifetime must cache deliveryNo for ordinary MySQL mocks without re-scanning SQL")
	}
}
