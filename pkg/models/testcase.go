package models

import "time"

type BodyType string
type Version string

const V1Beta1 = Version("api.keploy.io/v1beta1")

// BodyType constants for HTTP and gRPC
const (
	JSON            BodyType = "JSON"
	XML             BodyType = "XML"
	HTML            BodyType = "HTML"
	CSV             BodyType = "CSV"
	Plain           BodyType = "PLAIN"
	Utf8            BodyType = "utf-8"
	Binary          BodyType = "BINARY"
	GrpcCompression BodyType = "GRPC_COMPRESSION"
	GrpcLength      BodyType = "GRPC_LENGTH"
	GrpcData        BodyType = "GRPC_DATA"
	UnknownType     BodyType = "UNKNOWN"
)

var (
	currentVersion = V1Beta1
)

func SetVersion(V1 string) {
	currentVersion = Version(V1)
}

func GetVersion() (V1 Version) {
	return currentVersion
}

type LastUpdated struct {
	Author    string    `json:"author,omitempty" bson:"author,omitempty" yaml:"author,omitempty"`
	Timestamp time.Time `json:"timestamp,omitempty" bson:"timestamp,omitempty" yaml:"timestamp,omitempty"`
}

type TestCase struct {
	Version       Version                       `json:"version" bson:"version"`
	Kind          Kind                          `json:"kind" bson:"kind"`
	Name          string                        `json:"name" bson:"name"`
	Description   string                        `json:"description" bson:"description"`
	Created       int64                         `json:"created" bson:"created"`
	Updated       int64                         `json:"updated" bson:"updated"`
	Captured      int64                         `json:"captured" bson:"captured"`
	LastUpdated   *LastUpdated                  `json:"last_updated,omitempty" bson:"last_updated,omitempty" yaml:"last_updated,omitempty"`
	HTTPReq       HTTPReq                       `json:"http_req" bson:"http_req"`
	HTTPResp      HTTPResp                      `json:"http_resp" bson:"http_resp"`
	AllKeys       map[string][]string           `json:"all_keys" bson:"all_keys"`
	GrpcResp      GrpcResp                      `json:"grpcResp" bson:"grpcResp"`
	GrpcReq       GrpcReq                       `json:"grpcReq" bson:"grpcReq"`
	Anchors       map[string][]string           `json:"anchors" bson:"anchors"`
	Noise         map[string][]string           `json:"noise" bson:"noise"`
	Mocks         []*Mock                       `json:"mocks" bson:"mocks"`
	Type          string                        `json:"type" bson:"type"`
	Curl          string                        `json:"curl" bson:"curl"`
	IsLast        bool                          `json:"is_last" bson:"is_last"`
	Assertions    map[AssertionType]interface{} `json:"assertion" bson:"assertion"`
	HasBinaryFile bool                          `json:"has_binary_file" bson:"has_binary_file"`
	AppPort       uint16                        `json:"app_port" bson:"app_port"`
	// ClientAddr is the address (ip:port) of the client whose call the test
	// case recorded, as the application saw it: keploy's ingress names it
	// to the application in place of its own loopback address. Recorded
	// only: replay does not read it yet, and sends each test to the app as
	// before. Empty where the application was not shown the client (older
	// recordings, non-TCP clients, the caller not named), and with
	// record.omitClientAddr, which keeps it out of the test files.
	ClientAddr string `json:"client_addr,omitempty" bson:"client_addr,omitempty" yaml:"client_addr,omitempty"`
	// Real is the mock.real destinations the test case's request used in its
	// recording (design v14 §4): its replay runs on the real clock, and the
	// verdict asks that the run reach them. Written and read only under the
	// proven switch.
	Real []string `json:"real,omitempty" bson:"real,omitempty" yaml:"real,omitempty"`
	// LiveConnection is set by the recorder when, while the test's request
	// ran, the application asked questions on a connection someone else had
	// opened to it (a reverse tunnel, a WebSocket): the answer needed that
	// live connection, which a replay never has, so the test cannot be
	// replayed as recorded (LiveConnectionUse). nil for every other test
	// case. Its file holds it as the document's live_connection block
	// (yaml.NetworkTrafficDoc.LiveConnection).
	LiveConnection *LiveConnectionUse `json:"live_connection,omitempty" bson:"live_connection,omitempty" yaml:"live_connection,omitempty"`
	// Origin is, under the proven switch, the clock the test case's window
	// start (HTTPReq/GrpcReq.Timestamp) is on; its Comm and Exe
	// are unused. Only a record under the switch sets it; a file's is read and
	// carried whatever the switch (models.Origin). Its file holds it as the
	// document's origin block (yaml.NetworkTrafficDoc.Origin), so it is yaml
	// "-" here.
	Origin *Origin `json:"origin,omitempty" yaml:"-" bson:"origin,omitempty"`
	// SourcePod is a transient, never-persisted routing tag: the name of the
	// pod whose traffic produced this test case. Reentrancy seam for the
	// enterprise DaemonSet agent's per-pod attribution — it stamps this from
	// the capture context so the uploader can carry a per-pod source to the
	// control plane. json/yaml/bson "-" so it never lands in stored test-case
	// files or the upload body.
	SourcePod string `json:"-" yaml:"-" bson:"-"`
	// SchemaKey is the canonical static-dedup fingerprint of this test case,
	// stamped by the enterprise capture hook when cross-pod dedup is on. It
	// rides only the agent→control-plane upload (JSON) so the recording owner
	// can detect duplicates across pods; yaml/bson "-" keeps it out of stored
	// test-case files and backend rows. Empty when static dedup is off or the
	// fingerprint could not be computed — consumers must treat empty as
	// "cannot judge", never as "unique".
	SchemaKey string `json:"schema_key,omitempty" yaml:"-" bson:"-"`
	// SourceNode is a transient, never-persisted dedup-scope tag mirroring
	// SourcePod: the node whose (node-scoped) DaemonSet deduper first counted
	// this capture. The k8s-proxy control plane stamps it from the capture
	// frame at ingest so its cross-pod dedup funnel can tell "this scope's
	// own first copy" from "another scope's duplicate" — the scope must ride
	// each capture, not be inferred from mutable registries. Never set by
	// agents or on the wire ("-" everywhere).
	SourceNode string `json:"-" yaml:"-" bson:"-"`
	// CaptureID is the identity the agent gave this test case's request when
	// it captured it without --sync and without a Keploy-Test-Name: its
	// mocks' mapping entries, their owner and any revoke of it name it so
	// (CaptureIDPrefix). The test case itself is sent with no Name; the
	// recorder names it as it saves it and files what names the CaptureID
	// under that name. It rides only the agent's test-case stream; yaml/bson
	// "-" keeps it out of stored test cases. Empty for a test case with a
	// name of its own, and for a client that does not read capture ids
	// (OutgoingOptions.SupportsCaptureIDs).
	CaptureID string `json:"capture_id,omitempty" yaml:"-" bson:"-"`
	// ExpectedRewrite is set only on the copy of a test case a replay hands
	// to SimulateRequest for one send (replay's toSend), by a hook that
	// rewrote that copy's expected body before the answer is compared with
	// it: what the body was as recorded, and each place it rewrote. The
	// matcher then asserts each body-digest header recorded over that body
	// (an ETag) as the same digest of the answer's body, and the test's
	// result names the places (TestResult.Rewritten). Never persisted.
	ExpectedRewrite *ExpectedRewrite `json:"-" yaml:"-" bson:"-"`
}

// ExpectedRewrite is how a replay hook rewrote the expected body of the copy
// of a test case it was handed for one send (TestCase.ExpectedRewrite).
type ExpectedRewrite struct {
	// RecordedBody is the expected body as it was recorded, before the
	// rewrite: the body its digest headers were computed over.
	RecordedBody string
	// Places are the places rewritten.
	Places []RewrittenPlace
}

// RewrittenPlace is one place of a test case's expected response that a
// replay hook rewrote for one send, before the app's answer was compared with
// it: where, what it held as recorded, and why the hook rewrote it.
type RewrittenPlace struct {
	Where    string `json:"where" yaml:"where"`
	Recorded string `json:"recorded" yaml:"recorded"`
	Why      string `json:"why" yaml:"why"`
}

func (tc *TestCase) GetKind() string {
	return string(tc.Kind)
}

// AgentName is the name the agent knows tc by, and names it by in its
// mappings and revokes: its CaptureID when it has one, else its Name (which a
// recorder may change as it saves it).
func (tc *TestCase) AgentName() string {
	if tc.CaptureID != "" {
		return tc.CaptureID
	}
	return tc.Name
}

// CompletedAt is when the test case's exchange was complete, from the wire
// times the agent stamped: its response, else its request, HTTP or gRPC. Zero
// when it carries none: Created is when the agent built it, not when it ran.
func (tc *TestCase) CompletedAt() time.Time {
	for _, at := range [...]time.Time{tc.HTTPResp.Timestamp, tc.HTTPReq.Timestamp, tc.GrpcResp.Timestamp, tc.GrpcReq.Timestamp} {
		if !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

type NoiseParams struct {
	TestCaseID string              `json:"testCaseID"`
	EditedBy   string              `json:"editedBy"`
	Assertion  map[string][]string `json:"assertion"`
	Ops        string              `json:"ops"`
	AfterNoise map[string][]string `json:"afterNoise"`
}

// enum for ops
const (
	OpsAdd    = "ADD"
	OpsRemove = "REMOVE"
)
