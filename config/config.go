// Package config provides configuration structures for the application.
package config

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type Config struct {
	Path              string     `json:"path" yaml:"path" mapstructure:"path"`
	StorageFormat     string     `json:"storageFormat" yaml:"storageFormat" mapstructure:"storageFormat"` // serialization format for testcases/mocks/reports: "yaml" (default) or "json"
	AppName           string     `json:"appName" yaml:"appName" mapstructure:"appName"`
	AppID             uint64     `json:"appId" yaml:"appId" mapstructure:"appId"` // deprecated field
	Command           string     `json:"command" yaml:"command" mapstructure:"command"`
	Templatize        Templatize `json:"templatize" yaml:"templatize" mapstructure:"templatize"`
	Port              uint32     `json:"port" yaml:"port" mapstructure:"port"`
	E2E               bool       `json:"e2e" yaml:"e2e" mapstructure:"e2e"`
	DNSPort           uint32     `json:"dnsPort" yaml:"dnsPort" mapstructure:"dnsPort"`
	ProxyPort         uint32     `json:"proxyPort" yaml:"proxyPort" mapstructure:"proxyPort"`
	IncomingProxyPort uint16     `json:"incomingProxyPort" yaml:"incomingProxyPort" mapstructure:"incomingProxyPort"`
	Debug             bool       `json:"debug" yaml:"debug" mapstructure:"debug"`
	DisableTele       bool       `json:"disableTele" yaml:"disableTele" mapstructure:"disableTele"`
	DisableANSI       bool       `json:"disableANSI" yaml:"disableANSI" mapstructure:"disableANSI"`
	JSONOutput        bool       `json:"jsonOutput" yaml:"jsonOutput" mapstructure:"jsonOutput"`
	InDocker          bool       `json:"inDocker" yaml:"-" mapstructure:"inDocker"`
	ContainerName     string     `json:"containerName" yaml:"containerName" mapstructure:"containerName"`
	// LocalCLILogs opts a local interactive CLI process into clear sanitized
	// health URLs and destination host:port in replay logs. Embedded callers
	// (such as k8s-proxy) leave this false so replay logs stay {}-shaped.
	LocalCLILogs bool `json:"-" yaml:"-" mapstructure:"-"`
	// FromContainer names an already-running container to record against.
	// Mutually exclusive with Command: keploy re-creates that container under
	// its own namespaces through the Engine API instead of running a command.
	FromContainer  string              `json:"fromContainer" yaml:"fromContainer" mapstructure:"fromContainer"`
	NetworkName    string              `json:"networkName" yaml:"networkName" mapstructure:"networkName"`
	BuildDelay     uint64              `json:"buildDelay" yaml:"buildDelay" mapstructure:"buildDelay"`
	Test           Test                `json:"test" yaml:"test" mapstructure:"test"`
	Record         Record              `json:"record" yaml:"record" mapstructure:"record"`
	Report         Report              `json:"report" yaml:"report" mapstructure:"report"`
	Normalize      Normalize           `json:"normalize" yaml:"-" mapstructure:"normalize"`
	DisableMapping bool                `json:"disableMapping" yaml:"disableMapping" mapstructure:"disableMapping"`
	RetryPassing   bool                `json:"retryPassing" yaml:"retryPassing" mapstructure:"retryPassing"`
	ConfigPath     string              `json:"configPath" yaml:"configPath" mapstructure:"configPath"`
	BypassRules    []models.BypassRule `json:"bypassRules" yaml:"bypassRules" mapstructure:"bypassRules"`
	// SessionCalls declares HTTP and HTTP/2 calls that every test may be
	// served from any test's recording of them, such as a token the app
	// fetches once and caches. A recording made by this keploy serves each
	// test its own HTTP calls only (models.MetadataLifetimeKey), so a call
	// several tests need though only one recorded it misses in the others;
	// declaring it here serves it to every test, without recording again.
	// Each rule names a host, and optionally a method and either an exact
	// path or a path prefix (path and pathPrefix are mutually exclusive).
	// Under the proven switch (KEPLOY_PROVEN) a rule serves every test only
	// a recording made outside every test (in TestMain or at start-up), of
	// a call it names exactly: its method, and the whole path as path (or
	// as pathPrefix).
	SessionCalls []models.SessionCallRule `json:"sessionCalls,omitempty" yaml:"sessionCalls,omitempty" mapstructure:"sessionCalls"`
	// Redis declares, for a Redis the app writes in the run, the key shapes
	// that hold a word the app drew itself, such as a job's uuid.
	// Enterprise-only: consumed by the enterprise Redis parser; ignored in OSS builds.
	Redis RedisConfig `json:"redis,omitempty" yaml:"redis,omitempty" mapstructure:"redis"`
	// MysqlPorts pins destination ports to the MySQL parser, skipping
	// auto-detection for them; a non-empty list replaces the built-in
	// defaults (3306, 4000). The defaults are only a hint (a client that
	// speaks first there, as HTTP's does, is relayed as its protocol); a
	// listed port is pinned, so an HTTP service on a listed port gets no
	// answer. Needed in replay for a MySQL endpoint that
	// moved since the recording and is neither the recorded container nor
	// the recorded host (see DisableMysqlEndpointDrift; another port of
	// this machine (localhost, or any address of its own), or of the Docker
	// host at the container's gateway, always needs listing), and when
	// detection is disabled (DisableMysqlAutoDetect).
	MysqlPorts []uint32 `json:"mysqlPorts" yaml:"mysqlPorts" mapstructure:"mysqlPorts"`
	// DisableMysqlAutoDetect turns off automatic MySQL port detection.
	// With detection on (the default), keploy identifies MySQL on any
	// port by reading the server's handshake during record and by
	// recalling the port from recorded mocks during replay. Turn it off
	// to restore the strict port-list behaviour — then MySQL on a port
	// outside MysqlPorts will hang its handshake, and the defaults are
	// pinned to MySQL again, as listed ports are.
	DisableMysqlAutoDetect bool `json:"disableMysqlAutoDetect" yaml:"disableMysqlAutoDetect" mapstructure:"disableMysqlAutoDetect"`
	// DisablePgTimeSliceCohort turns off, for this project, the PostgreSQL
	// v3 replayer's time-slice fallback, as KEPLOY_PG_V3_TIMESLICE_COHORT=0
	// does for a process (either one turns it off). When a query matches no
	// recording on its parameter types and values (the driver sends other
	// parameter types than when recording, or a value changes every run),
	// the fallback serves the query's recordings in record order, checking
	// only how many parameters it has and their formats: with values that
	// are genuinely non-deterministic that is the answer wanted, but when
	// the query was recorded with other values (another user's row) it is
	// another call's answer. Turned off, such a query is a miss. Under
	// KEPLOY_PROVEN=1 the fallback serves only the recording of the live
	// values.
	DisablePgTimeSliceCohort bool `json:"disablePgTimeSliceCohort" yaml:"disablePgTimeSliceCohort" mapstructure:"disablePgTimeSliceCohort"`
	// DisableMysqlEndpointDrift stops replay from serving recorded MySQL
	// mocks on a port the recording never saw. Detection still runs; only
	// the moved-endpoint judgement is turned off.
	//
	// Leave it on (the default) unless a dependency is being misread. Replay
	// serves MySQL on a port the recording never saw only when the
	// connection reaches the container the recording reached MySQL in, or
	// the host it reached it on (never this machine, nor the Docker host at
	// the container's gateway, at the address /etc/hosts gives
	// host.docker.internal, or at an address of its own the keploy CLI gave
	// the agent) with the port moved, and its client has not
	// spoken; any other moved endpoint, another localhost port among them,
	// needs its port in MysqlPorts. A non-MySQL
	// service on the recorded host (a client-first one that had not spoken
	// yet) can still be answered with a handshake it did not ask for: this
	// is the escape hatch for that, and unlike DisableMysqlAutoDetect it
	// keeps record-time detection working.
	DisableMysqlEndpointDrift bool     `json:"disableMysqlEndpointDrift" yaml:"disableMysqlEndpointDrift" mapstructure:"disableMysqlEndpointDrift"`
	EnableTesting             bool     `json:"enableTesting" yaml:"-" mapstructure:"enableTesting"`
	GenerateGithubActions     bool     `json:"generateGithubActions" yaml:"generateGithubActions" mapstructure:"generateGithubActions"`
	KeployContainer           string   `json:"keployContainer" yaml:"keployContainer" mapstructure:"keployContainer"`
	KeployNetwork             string   `json:"keployNetwork" yaml:"keployNetwork" mapstructure:"keployNetwork"`
	CommandType               string   `json:"cmdType" yaml:"cmdType" mapstructure:"cmdType"`
	Contract                  Contract `json:"contract" yaml:"contract" mapstructure:"contract"`
	Mock                      MockCmd  `json:"mock" yaml:"mock" mapstructure:"mock"`
	Agent                     Agent    `json:"agent" yaml:"agent" mapstructure:"agent"`
	Async                     Async    `json:"async" yaml:"async" mapstructure:"async"`
	InCi                      bool     `json:"inCi" yaml:"inCi" mapstructure:"inCi"`
	InstallationID            string   `json:"-" yaml:"-" mapstructure:"-"`
	ServerPort                uint32   `json:"serverPort" yaml:"serverPort" mapstructure:"serverPort"`
	Version                   string   `json:"-" yaml:"-" mapstructure:"-"`
	APIServerURL              string   `json:"-" yaml:"-" mapstructure:"-"`
	GitHubClientID            string   `json:"-" yaml:"-" mapstructure:"-"`
	// InMemoryCompose holds docker-compose YAML content in memory to avoid writing
	// sensitive environment variables (secrets, tokens) to disk. When set, the
	// compose command uses "-f -" and pipes this content via stdin.
	InMemoryCompose []byte `json:"-" yaml:"-" mapstructure:"-"`
}

type Agent struct {
	models.SetupOptions
	// UpstreamTLSVerifySet / UpstreamTLSCACertSet record that the
	// corresponding --upstream-tls-* flag was PRESENT on this agent's argv,
	// as opposed to merely sitting at its zero value.
	//
	// They exist because a bare bool cannot express the difference between
	// "the orchestrator said false" and "the orchestrator said nothing", and
	// that difference is the entire off switch: the orchestrator forwards its
	// resolved value unconditionally as --upstream-tls-verify=%t, and a native
	// agent ALSO reads the very same keploy.yml through --config-path. Without
	// the marker the agent has to guess, and the only safe-looking guess (OR
	// the two) makes `--upstream-tls-verify=false` a no-op on native while it
	// works under docker. See proxy.resolveUpstreamTLSConfig.
	//
	// Not user configuration — set by the CLI flag parser, never read from
	// keploy.yml, hence the "-" tags.
	UpstreamTLSVerifySet bool `json:"-" yaml:"-" mapstructure:"-"`
	UpstreamTLSCACertSet bool `json:"-" yaml:"-" mapstructure:"-"`
}

// Async configures the async-egress engine. Empty Lanes => feature off,
// record & replay byte-identical to today.
type Async struct {
	Lanes []models.AsyncLane `json:"lanes" yaml:"lanes" mapstructure:"lanes"`
}

type Templatize struct {
	TestSets []string `json:"testSets" yaml:"testSets" mapstructure:"testSets"`
	// TestSetsFromCommandLine says TestSets is the command line's own
	// (-t/--testsets), not keploy.yml's: with the proven switch off, only a
	// name the command line gave that is not recorded is refused.
	TestSetsFromCommandLine bool `json:"-" yaml:"-" mapstructure:"-"`
}

type Record struct {
	Filters     []models.Filter `json:"filters" yaml:"filters" mapstructure:"filters"`
	BasePath    string          `json:"basePath" yaml:"basePath" mapstructure:"basePath"`
	RecordTimer time.Duration   `json:"recordTimer" yaml:"recordTimer" mapstructure:"recordTimer"`
	Metadata    string          `json:"metadata" yaml:"metadata" mapstructure:"metadata"`
	// IgnoreStaticAssets skips recording successful GET/HEAD responses for web
	// static assets (CSS, JavaScript, fonts, images, audio, video) as test cases.
	IgnoreStaticAssets bool `json:"ignoreStaticAssets" yaml:"ignoreStaticAssets" mapstructure:"ignoreStaticAssets"`
	// OmitClientAddr leaves each recorded test case's client_addr (the
	// caller's ip:port, the end user's) out of the test files. The app is
	// still shown its real caller while it is recorded; only the copy in the
	// test case is not kept. Defaults to false: client_addr is recorded.
	OmitClientAddr bool `json:"omitClientAddr" yaml:"omitClientAddr" mapstructure:"omitClientAddr"`
	// TestCaseNaming controls how default test case filenames are generated.
	// "descriptive" (default) derives a slug from the HTTP method+path or gRPC service/method.
	// "sequential" preserves the legacy `test-N.yaml` numbering.
	TestCaseNaming string `json:"testCaseNaming" yaml:"testCaseNaming" mapstructure:"testCaseNaming"`
	Synchronous    bool   `json:"sync" yaml:"sync" mapstructure:"sync"`
	EnableSampling int    `json:"enableSampling" yaml:"enableSampling"`
	// ChannelBindingShim enables the SCRAM-SHA-256-PLUS channel-binding shim.
	// The shim attaches eBPF uprobes to libcrypto's X509_digest and rewrites the
	// cert-hash libpq folds into the SCRAM proof, so postgres clients running
	// with channel_binding=require still authenticate through keploy's TLS MITM
	// against the REAL upstream postgres at record time. Replay does not forward
	// to the real database — postgres traffic is served from mocks, no SCRAM
	// handshake actually completes against postgres — so the shim is record-only.
	// OSS builds have no implementation registered and ignore this flag entirely;
	// builds with a registered factory respect it. Defaults to false; flip to
	// true in keploy.yml under record: to opt in. Requires CAP_BPF + a kernel
	// that allows bpf_probe_write_user; without those the factory returns an
	// error and the proxy keeps working for non-PLUS clients.
	ChannelBindingShim bool   `json:"channelBindingShim" yaml:"channelBindingShim" mapstructure:"channelBindingShim"`
	MemoryLimit        uint64 `json:"memoryLimit" yaml:"memoryLimit" mapstructure:"memoryLimit"`
	GlobalPassthrough  bool   `json:"globalPassthrough" yaml:"globalPassthrough" mapstructure:"globalPassthrough"`
	// SkipTLSTrustEnv is a runtime-only flag set by embedders whose recording
	// mode performs no TLS MITM (for example, proxyless / passive TLS capture)
	// so Keploy does not inject MITM CA / trustStore env vars on the app
	// container.
	SkipTLSTrustEnv bool `json:"-" yaml:"-" mapstructure:"-"`
	// DisableHandshakeHold: by default the proxy holds each connection's
	// handshake until the real destination answers, so a refused or
	// unreachable dependency fails the application's connect as it would
	// without keploy (docs/reference/recording-proxy-handshakes.md). Set it to
	// accept every connection at once instead.
	DisableHandshakeHold bool   `json:"disableHandshakeHold" yaml:"disableHandshakeHold" mapstructure:"disableHandshakeHold"`
	TLSPrivateKeyPath    string `json:"tlsPrivateKeyPath" yaml:"tlsPrivateKeyPath" mapstructure:"tlsPrivateKeyPath"`
	// UpstreamTLS controls whether keploy authenticates the REAL upstream
	// server when it dials out on the application's behalf. TLSPrivateKeyPath
	// above is the client half of the same story (upstream mTLS); this is the
	// root half. See the UpstreamTLS type for why it is off by default.
	UpstreamTLS UpstreamTLS `json:"upstreamTls" yaml:"upstreamTls" mapstructure:"upstreamTls"`
	// MockFormat selects the on-disk format for recorded mocks.
	// "" or "yaml" (default) writes mocks.yaml — human-readable, the
	// format all tooling expects. "gob" writes a binary mocks.gob — a
	// ~28% CPU reduction on the record client at high throughput, at
	// the cost of not being grep/diff-friendly and having no cross-
	// Go-version stability contract. The env var KEPLOY_MOCK_FORMAT
	// takes precedence over this field for ad-hoc experimentation.
	MockFormat string `json:"mockFormat,omitempty" yaml:"mockFormat,omitempty" mapstructure:"mockFormat"`
	// CapturePackets toggles raw network packet capture on the proxy ports
	// during recording. When enabled, a pcap file is written into the
	// freshly-created test-set directory under the keploy folder.
	CapturePackets bool `json:"capturePackets" yaml:"capturePackets" mapstructure:"capturePackets"`
	// OpportunisticTLSIntercept enables a "sniff first, hijack if TLS"
	// passthrough mode. The proxy lets the app and upstream talk to
	// each other (relaying bytes verbatim, like GlobalPassthrough)
	// while peeking each chunk for the start of a TLS handshake.
	// As soon as a chunk on the client side starts with a TLS
	// ClientHello, the proxy hijacks: it terminates TLS with the
	// client (presenting keploy's MITM cert, with KeyLogWriter
	// wired so the keylog file populates), opens a fresh tls.Client
	// to the upstream, and then relays cleartext both ways without
	// parser dispatch or mock recording. This gives a decryptable
	// pcap for sessions that would otherwise have been pure
	// passthrough — handy for debugging captured TLS traffic.
	//
	// Independent of GlobalPassthrough — the two flags are
	// alternatives, not a hierarchy. When OpportunisticTLSIntercept
	// is set it takes precedence; the proxy ignores
	// GlobalPassthrough for that connection's outcome.
	//
	// Caveats: cert pinning breaks the same way it does for default
	// record mode (the app must trust keploy's CA); SCRAM-*-PLUS
	// and other channel-binding mechanisms reject the MITM cert and
	// must be disabled client-side; MITM-incompatible workloads
	// should stick with GlobalPassthrough.
	OpportunisticTLSIntercept bool `json:"opportunisticTlsIntercept" yaml:"opportunisticTlsIntercept" mapstructure:"opportunisticTlsIntercept"`

	// RecordBuffer tunes the per-connection record buffer. Defaults
	// suit ~99% of workloads; only touch these if you see "mock
	// incomplete" warnings with reason "per_conn_cap" in the agent logs.
	RecordBuffer RecordBuffer `json:"recordBuffer" yaml:"recordBuffer" mapstructure:"recordBuffer"`

	// PassThroughPorts / PassThroughHosts configure telemetry-egress passthrough:
	// destinations keploy should not record as normal dependencies. Each rule is
	// {port|host, mode} where mode is "skip" (never record; synthesize success on
	// replay) or "recordOne" (record exactly one exchange per host/port/path/method
	// and serve it body-agnostically for every matching call on replay). Hosts are
	// required to catch TLS-encrypted telemetry whose port isn't observable at
	// capture. Built-in telemetry defaults (OTLP /v1/traces, Pyroscope /ingest,
	// Azure App Insights host) are merged in unless overridden. See models.PassThroughRule.
	PassThroughPorts []models.PassThroughRule `json:"passThroughPorts,omitempty" yaml:"passThroughPorts,omitempty" mapstructure:"passThroughPorts"`
	PassThroughHosts []models.PassThroughRule `json:"passThroughHosts,omitempty" yaml:"passThroughHosts,omitempty" mapstructure:"passThroughHosts"`
	// WorkerMocks are the user's worker-mock rules (models.WorkerMockRule):
	// calls the application makes on its own rather than for one test,
	// typically once in each of its worker processes (a JWKS fetch, an ORM's
	// schema read). keploy record adds each mock a rule matches to the set's
	// worker scope, and keploy test serves those to every test, so a test
	// that reaches a cold worker process is answered whichever test recorded
	// the call. Validated when the config is read.
	WorkerMocks []models.WorkerMockRule `json:"workerMocks,omitempty" yaml:"workerMocks,omitempty" mapstructure:"workerMocks"`
}

// UpstreamTLS configures the upstream (destination-side) leg of keploy's TLS
// MITM during record. Being a MITM constrains only the CLIENT-facing leg — the
// cert keploy presents to the app is minted by keploy's own CA. The upstream
// leg is an ordinary Go TLS client, so verifying the real server costs nothing
// extra: crypto/tls uses the host's system root pool when RootCAs is nil, and
// the agent additionally embeds the Mozilla NSS roots
// (from golang.org/x/crypto/x509roots/fallback) for images with no trust store.
//
// Verify nevertheless defaults to FALSE, and the reason is fidelity, not a
// missing CA bundle: a recording proxy must never be stricter than the
// application it records. An app connecting with `sslmode=require` (postgres)
// or `tls=skip-verify` (go-sql-driver/mysql) has deliberately chosen to encrypt
// without authenticating its upstream. If keploy authenticated on its behalf it
// would refuse connections the app would happily have made — and the failure is
// silent rather than loud: on a dest-side handshake error the supervisor falls
// through to raw passthrough, so the application keeps working while the mock
// is DROPPED. The user sees a healthy app and a mysteriously empty mocks.yaml.
// Self-signed upstreams and Kubernetes ClusterIP destinations whose cert SAN
// does not match the address keploy dials both land in exactly that hole.
//
// Turn Verify on when the recording itself is security-relevant — e.g. recording
// against public APIs in a regulated environment, where an on-path attacker at
// record time could poison a mock set that later gates CI.
type UpstreamTLS struct {
	// Verify turns on certificate verification for keploy's own outbound TLS
	// dials. False (the default) preserves today's behaviour exactly.
	Verify bool `json:"verify" yaml:"verify" mapstructure:"verify"`
	// CACert is an optional path to a PEM file of extra trust anchors, appended
	// to the system pool (or, on an image with no trust store, to keploy's
	// embedded Mozilla NSS roots). Use it for private/internal CAs instead of
	// installing them into the agent's OS trust store. Only consulted when
	// Verify is true. The path is resolved on the AGENT's filesystem, which for
	// docker/k8s runs is not the host's — bind-mount the file or pass a path
	// that exists inside the agent container.
	CACert string `json:"caCert" yaml:"caCert" mapstructure:"caCert"`
}

// RecordBuffer tunes the per-connection recording queue used by the
// agent's relay.
//
// MaxMemoryPerConnection is the one that bounds recording: the queue is
// bounded by BYTES, and exceeding that budget is the only condition under
// which a chunk is refused (reason "per_conn_cap"), marking the in-flight
// mock incomplete. The forward path is unaffected — user traffic always
// succeeds.
//
// QueueSize sizes the hand-off channel between the recorder and the parser.
// It no longer bounds the recording queue itself, so it is not the knob to
// reach for when mocks come back incomplete; raising MaxMemoryPerConnection
// is. It was previously a slot count on an internal staging channel, and
// running out of slots produced a "channel_full" drop — that failure mode no
// longer exists, because bounding by slots discarded bursts of many small
// chunks that used almost no memory (the boot-time "no mocks" loss).
//
// ConsumerStallGrace bounds teardown, not steady state: it is how long a
// closing connection waits on a parser that has stopped draining before
// giving up on the chunks still queued for it.
//
// Env vars KEPLOY_RECORD_MAX_MEMORY_PER_CONN, KEPLOY_RECORD_QUEUE_SIZE and
// KEPLOY_RECORD_CONSUMER_STALL_GRACE and KEPLOY_RECORD_HALF_CLOSE_GRACE
// override the yaml/flag values when set.
type RecordBuffer struct {
	// MaxMemoryPerConnection caps the bytes the recorder may hold
	// in the per-connection queue while the parser catches up.
	// Maps to relay.Config.PerConnCap. Zero resolves to the relay's
	// built-in default (64 MiB). Increase if you see drops with
	// reason "per_conn_cap" — usually means responses are larger
	// than the default budget (e.g. >10 MB query results).
	MaxMemoryPerConnection uint64 `json:"maxMemoryPerConnection" yaml:"maxMemoryPerConnection" mapstructure:"maxMemoryPerConnection"`

	// QueueSize is the number of chunk slots in the hand-off channel
	// between the recorder and the parser. Each slot holds one ~32 KiB
	// chunk. Maps to relay.Config.TeeChanBuf. Zero resolves to the
	// relay's built-in default (1024).
	//
	// This does NOT bound how much the recorder may buffer — that is
	// MaxMemoryPerConnection — so raising it will not stop
	// "per_conn_cap" drops.
	QueueSize int `json:"queueSize" yaml:"queueSize" mapstructure:"queueSize"`

	// ConsumerStallGrace bounds how long the recorder waits on a parser
	// that has stopped draining before abandoning the chunks still queued
	// for it. Maps to relay.Config.ConsumerStallGrace. Zero resolves to
	// the relay's built-in default (2s).
	//
	// It bounds STALLED time, not elapsed time: the wait ends the moment
	// the parser takes anything at all, so a merely slow parser still
	// receives every chunk. The bound is consulted only after the
	// connection closes, so it costs nothing on a healthy connection.
	//
	// Raise it if a teardown-time parser is slow enough to look dead and
	// you see drops with reason "consumer_gone"; lower it to cap how long
	// a connection with a genuinely dead parser lingers at teardown.
	ConsumerStallGrace time.Duration `json:"consumerStallGrace" yaml:"consumerStallGrace" mapstructure:"consumerStallGrace"`

	// HalfCloseGrace bounds how long the recorder keeps copying the
	// surviving direction after one side has half-closed (sent FIN while
	// still able to receive). Maps to relay.Config.HalfCloseGrace. Zero
	// resolves to the relay's built-in default (10s); NEGATIVE disables
	// half-close entirely, restoring the pre-#4538 behaviour of tearing
	// both directions down on the first EOF.
	//
	// It bounds IDLE time, not total time — every forwarded chunk
	// re-arms it — so it only has to cover the gap before a peer starts
	// answering, never the length of the answer.
	HalfCloseGrace time.Duration `json:"halfCloseGrace" yaml:"halfCloseGrace" mapstructure:"halfCloseGrace"`
}

// MockCmd configures the `keploy mock record|replay` flow — using Keploy as a
// framework-agnostic mocking layer for a user's own test runner (pytest, go
// test, jest/playwright, mobile UI tests). Unlike record/test it captures ONLY
// outgoing dependency calls (no incoming test cases) into a single named mock
// set, and on replay serves that set back to the wrapped runner.
type MockCmd struct {
	// Name is the mock set to record into / replay from (the on-disk directory
	// under keploy/, and the registry key). Defaults to "default". Re-recording
	// the same name overwrites its mocks in place so a CI "re-record on merge to
	// main" job produces a reviewable diff rather than an accumulating pile of
	// test-set-N directories.
	Name string `json:"name" yaml:"name" mapstructure:"name"`
	// OnMiss is the replay-time miss policy: "fail" (default — deterministic,
	// a miss is a hard error), "passthrough" (dial the real dependency, don't
	// persist), or "record" (dial the real dependency AND append the new call
	// to the set — VCR-style new_episodes for incremental refresh).
	OnMiss string `json:"onMiss" yaml:"onMiss" mapstructure:"onMiss"`
	// Strict makes replay exit non-zero if a call missed its recorded mock, so
	// a drifted dependency contract fails the build even when the runner
	// passed. A miss that counts against no test by itself does not: a DNS
	// lookup's, or one on a connection whose client sent nothing
	// (models.UnmatchedCall.CountsAgainstTest).
	Strict bool `json:"strict" yaml:"strict" mapstructure:"strict"`
	// Local forces the file-backed store even when a cloud registry is
	// configured (enterprise). Registry-first by default; --local opts out.
	Local bool `json:"local" yaml:"local" mapstructure:"local"`
	// RecordTimer optionally bounds a record session (e.g. "30s"); the wrapped
	// runner exiting on its own ends recording first in almost all cases.
	RecordTimer time.Duration `json:"recordTimer" yaml:"recordTimer" mapstructure:"recordTimer"`
	// EmitMockEvents logs one line per mock as it is first served, so a client
	// driving keploy (an IDE, a desktop API client) can show which dependency
	// calls came from disk while the run is still going. Off by default: the
	// lines are for a machine reading stdout, and a human watching a terminal
	// does not want one per database round-trip.
	//
	// It exists because there was previously NO per-mock signal at replay time
	// at any log level — only aggregate counts — so every client had to infer
	// "served" from something else and present a guess as a measurement.
	EmitMockEvents bool `json:"emitMockEvents" yaml:"emitMockEvents" mapstructure:"emitMockEvents"`
	// MinCoverage fails a replay whose test run covered less than this
	// percentage of the code (0 disables it). The number is the runner's own
	// coverage report for that run -- go test -coverprofile, lcov, Cobertura
	// or JaCoCo -- so the floor is only as real as the report: a run that
	// writes none fails the gate rather than passing it unmeasured.
	MinCoverage float64 `json:"minCoverage" yaml:"minCoverage" mapstructure:"minCoverage"`
	// CoverageReport names the coverage report the test command writes, when
	// it is not one of the runners' default locations. Relative to the
	// directory keploy runs in.
	CoverageReport string `json:"coverageReport" yaml:"coverageReport" mapstructure:"coverageReport"`
	// RecordRequests captures the app's incoming requests as test cases, on by default; needs --pass-through-ports <app port>.
	RecordRequests bool `json:"recordRequests" yaml:"recordRequests" mapstructure:"recordRequests"`
	// RunOnly names the only tests a replay runs (a subtest of a named test
	// runs with it); every other test's harness is told to skip it. Empty runs
	// every test. It takes precedence over any gate a wrapping build installs.
	RunOnly []string `json:"runOnly" yaml:"runOnly" mapstructure:"runOnly"`
	// Real lists the destinations every run reaches for real, never recorded
	// and never mocked, in record, in judging and in CI, for keploy mock and
	// keploy test alike (design v14 §4): address entries (localhost:5432,
	// 10.0.4.7:6379), name entries (auth.example.com:8443) and container
	// entries (container:redis). Read only under the proven switch
	// (KEPLOY_PROVEN=1); without it the key is ignored.
	Real []string `json:"real,omitempty" yaml:"real,omitempty" mapstructure:"real"`
	// TimeForm turns on the learn step's time default under the proven
	// switch (models.ScopeTableReq.TimeForm, learn.Input.TimeForm): a
	// changed time passes at replay with any value of the type and form it
	// was recorded in. keploy.yml does not set it: the command that runs
	// the replay does (keploy's T2 commands, unless keploy.yml asks for
	// strict times). Off, times are decided by the clock checks alone.
	TimeForm bool `json:"-" yaml:"-" mapstructure:"-"`
}

type Contract struct {
	Services []string `json:"services" yaml:"services" mapstructure:"services"`
	Tests    []string `json:"tests" yaml:"tests" mapstructure:"tests"`
	Path     string   `json:"path" yaml:"path" mapstructure:"path"`
	Download bool     `json:"download" yaml:"download" mapstructure:"download"`
	Generate bool     `json:"generate" yaml:"generate" mapstructure:"generate"`
	Driven   string   `json:"driven" yaml:"driven" mapstructure:"driven"`
	Mappings Mappings `json:"mappings" yaml:"mappings" mapstructure:"mappings"`
}

type Mappings struct {
	ServicesMapping map[string][]string `json:"servicesMapping" yaml:"servicesMapping" mapstructure:"servicesMapping"`
	Self            string              `json:"self" yaml:"self" mapstructure:"self"`
}

type Normalize struct {
	SelectedTests []SelectedTests `json:"selectedTests" yaml:"selectedTests" mapstructure:"selectedTests"`
	TestRun       string          `json:"testReport" yaml:"testReport" mapstructure:"testReport"`
	AllowHighRisk bool            `json:"allowHighRisk" yaml:"allowHighRisk" mapstructure:"allowHighRisk"`
	EditedBy      string          `json:"-" yaml:"-" mapstructure:"-"`
}

// DefaultHealthPollTimeout is how long the pre-test wait asks for an HTTP
// answer when test.healthPollTimeout is unset or non-positive (see
// Test.HealthPollTimeout). It never ends the wait for the app to accept a
// connection on its port: only the app's exit or the user's stop does.
//
// It lives here, not beside the gate, because the yaml default in
// config/default.go and the code fallback are two sources of truth for the same
// number and nothing else makes them agree — the same reasoning as
// relay.DefaultConsumerStallGrace. config/default_test.go asserts the parsed
// yaml against this constant, so changing one without the other fails a test
// instead of silently shipping a keploy.yml that disagrees with the code.
//
// Three minutes, not one. The bound is paid ONLY by an app that is not yet
// serving: a ready app satisfies the gate on its first probe, so raising it costs
// a healthy run nothing. A cold application start on a loaded shared runner —
// the condition the gate exists for — was measured at 17-28s for the process and
// ~55s from spawn to first serve. Past it the wait settles for the app's TCP
// accept and warns, so an over-generous value can never fail a run that would
// otherwise pass.
const DefaultHealthPollTimeout = 3 * time.Minute

// RedisConfig is keploy.yaml's redis block (enterprise-only: parsed here and
// forwarded to the enterprise Redis parser; ignored in OSS builds).
type RedisConfig struct {
	Drawn []RedisDrawnPlace `json:"drawn,omitempty" yaml:"drawn,omitempty" mapstructure:"drawn"`
}

// RedisDrawnPlace is one enterprise-only Redis key shape: literal text, {draw}
// where a word the app drew stands (32 or 24 hex digits, or a dashed uuid) and
// {same} where a word must equal the recording's, as in rq:job:{draw}. Ignored
// in OSS builds.
type RedisDrawnPlace struct {
	Key string `json:"key" yaml:"key" mapstructure:"key"`
}

// DrawnKeys is the declared key shapes.
func (c RedisConfig) DrawnKeys() []string {
	keys := make([]string, 0, len(c.Drawn))
	for _, p := range c.Drawn {
		keys = append(keys, p.Key)
	}
	return keys
}

type Test struct {
	SelectedTests     map[string][]string `json:"selectedTests" yaml:"selectedTests" mapstructure:"selectedTests"`
	GlobalNoise       Globalnoise         `json:"globalNoise" yaml:"globalNoise" mapstructure:"globalNoise"`
	ReplaceWith       ReplaceWith         `json:"replaceWith" yaml:"replaceWith" mapstructure:"replaceWith"`
	Delay             uint64              `json:"delay" yaml:"delay" mapstructure:"delay"`
	HealthURL         string              `json:"healthUrl" yaml:"healthUrl" mapstructure:"healthUrl"`                         // optional HTTP(S) URL polled before firing the first test; with no 2xx within healthPollTimeout the first test waits for the app to accept a connection on its port instead
	HealthPollTimeout time.Duration       `json:"healthPollTimeout" yaml:"healthPollTimeout" mapstructure:"healthPollTimeout"` // how long the pre-test wait asks for an HTTP answer (healthUrl's 2xx, or any answer on the app's port once it accepts) before it settles for the app accepting a TCP connection on its port; that accept is waited for with no time limit, until the app exits or keploy is stopped
	HealthPath        string              `json:"healthPath" yaml:"healthPath" mapstructure:"healthPath"`                      // optional request path probed on the app's OWN auto-detected address (docker/compose published port, or appReadyProbeAddr) before the first test. Unlike healthUrl it needs no host or port, so it works when the published port is assigned at runtime. Any completed HTTP response counts as ready — a health endpoint returning 503 has still proved the app is answering. Empty uses a keploy-reserved probe path.
	HealthScheme      string              `json:"healthScheme" yaml:"healthScheme" mapstructure:"healthScheme"`                // optional override for the readiness probe scheme ("http" or "https"). Empty (the default) uses the scheme the recorded tests actually dial; only consulted when the app is probed over HTTP, and ignored entirely when healthUrl is set.
	AppReadyProbeAddr string              `json:"appReadyProbeAddr" yaml:"appReadyProbeAddr" mapstructure:"appReadyProbeAddr"` // optional host:port TCP-polled after the --delay floor (bounded by healthPollTimeout) before firing the first test — the TCP-accept analog of healthUrl for apps with no HTTP health endpoint (e.g. a k8s replay pod's app Service, or a native app on a fixed port). Empty preserves the fixed --delay behavior. Unlike test.port it NEVER affects request routing; it is only a readiness probe.

	// SelectedFromCommandLine says SelectedTests is the command line's own
	// (-t/--test-sets), not keploy.yml's: with the proven switch off, only a
	// name the command line gave that is not recorded is refused; one
	// keploy.yml inherited is left out with a warning (Replayer.selectTestSets).
	SelectedFromCommandLine bool `json:"-" yaml:"-" mapstructure:"-"`

	// Shard is `keploy test --shard i/n`: run only the test sets whose
	// name hashes to shard i of n, splitting a suite across parallel CI
	// jobs. Empty (the default) runs every selected set. Mocks are per
	// test set, so sharding needs no cross-set coordination. See
	// ParseShard and ShardOf.
	Shard string `json:"shard,omitempty" yaml:"shard,omitempty" mapstructure:"shard"`

	// APITimeoutSet says APITimeout is the user's own: --api-timeout, or
	// test.apiTimeout in keploy.yml. Under the proven switch it is the only
	// bound on the app's answer to a test case. keploy sets none of its
	// own (design v14 rule 15, row W1): without it a test waits for the
	// app's answer however long a loaded machine takes.
	APITimeoutSet bool `json:"-" yaml:"-" mapstructure:"-"`

	// DisableAppReadyProbe turns off the app-readiness probing that
	// runs before the first test fires — the docker/compose
	// published-port gates, AppReadyProbeAddr, and the resolved
	// test-target fallback — and every other connect-then-close dial
	// of the app's address: the reset re-send's readiness re-gate, and
	// the wait of a test request the app refused. --health-url is still
	// polled, as an explicit operator request rather than an inferred
	// probe. For an app whose process keploy runs, its exit ends the
	// waits, so they have no time limit: past HealthPollTimeout the
	// health URL is polled on until it answers 2xx, saying every so
	// often that it still waits, and a refused test request is sent
	// again every so often instead of being preceded by a probe. For
	// any other, the waits stay bounded: past HealthPollTimeout the
	// fixed Delay, and the bounded re-sends of a refused request.
	//
	// It exists for embedders that drive replay as a library in an
	// environment where a connect-then-close probe is DESTRUCTIVE.
	// keploy/k8s-proxy is the motivating case: on its cluster-mode path
	// the app is reached through a kubectl port-forward, and probing it
	// can make kubelet's SPDY relay tear the session down ("lost
	// connection to pod"), killing the app and agent forwards together.
	//
	// Leaving a gate input unset is NOT a reliable way to express this:
	// such a caller still sets Test.Host (it rewrites recorded request
	// URLs), and the resolved-test-target fallback will reach for that
	// address and probe it. Intent has to be stated, not inferred.
	DisableAppReadyProbe   bool                `json:"disableAppReadyProbe" yaml:"disableAppReadyProbe" mapstructure:"disableAppReadyProbe"`
	Host                   string              `json:"host" yaml:"host" mapstructure:"host"`
	Port                   uint32              `json:"port" yaml:"port" mapstructure:"port"`
	GRPCPort               uint32              `json:"grpcPort" yaml:"grpcPort" mapstructure:"grpcPort"`
	SSEPort                uint32              `json:"ssePort" yaml:"ssePort" mapstructure:"ssePort"`
	Protocol               ProtocolConfig      `json:"protocol" yaml:"protocol" mapstructure:"protocol"`
	APITimeout             uint64              `json:"apiTimeout" yaml:"apiTimeout" mapstructure:"apiTimeout"`
	SkipCoverage           bool                `json:"skipCoverage" yaml:"skipCoverage" mapstructure:"skipCoverage"`                   // boolean to capture the coverage in test
	CoverageReportPath     string              `json:"coverageReportPath" yaml:"coverageReportPath" mapstructure:"coverageReportPath"` // directory path to store the coverage files
	IgnoreOrdering         bool                `json:"ignoreOrdering" yaml:"ignoreOrdering" mapstructure:"ignoreOrdering"`
	MongoPassword          string              `json:"mongoPassword" yaml:"mongoPassword" mapstructure:"mongoPassword"`
	Language               models.Language     `json:"language" yaml:"language" mapstructure:"language"`
	RemoveUnusedMocks      bool                `json:"removeUnusedMocks" yaml:"removeUnusedMocks" mapstructure:"removeUnusedMocks"`
	PreserveFailedMocks    bool                `json:"preserveFailedMocks" yaml:"preserveFailedMocks" mapstructure:"preserveFailedMocks"` // skip mock pruning when tests fail (set by k8s-proxy autoreplay)
	FallBackOnMiss         bool                `json:"fallBackOnMiss" yaml:"fallBackOnMiss" mapstructure:"fallBackOnMiss"`                // Deprecated: this flag is ignored. Replay is now always deterministic.
	JacocoAgentPath        string              `json:"jacocoAgentPath" yaml:"jacocoAgentPath" mapstructure:"jacocoAgentPath"`
	BasePath               string              `json:"basePath" yaml:"basePath" mapstructure:"basePath"`
	Mocking                bool                `json:"mocking" yaml:"mocking" mapstructure:"mocking"`
	IgnoredTests           map[string][]string `json:"ignoredTests" yaml:"ignoredTests" mapstructure:"ignoredTests"`
	DisableLineCoverage    bool                `json:"disableLineCoverage" yaml:"disableLineCoverage" mapstructure:"disableLineCoverage"`
	UpdateTemplate         bool                `json:"updateTemplate" yaml:"updateTemplate" mapstructure:"updateTemplate"`
	MustPass               bool                `json:"mustPass" yaml:"mustPass" mapstructure:"mustPass"`
	MaxFailAttempts        uint32              `json:"maxFailAttempts" yaml:"maxFailAttempts" mapstructure:"maxFailAttempts"`
	MaxFlakyChecks         uint32              `json:"maxFlakyChecks" yaml:"maxFlakyChecks" mapstructure:"maxFlakyChecks"`
	ProtoFile              string              `json:"protoFile" yaml:"protoFile" mapstructure:"protoFile"`
	ProtoDir               string              `json:"protoDir" yaml:"protoDir" mapstructure:"protoDir"`
	ProtoInclude           []string            `json:"protoInclude" yaml:"protoInclude" mapstructure:"protoInclude"`
	CompareAll             bool                `json:"compareAll" yaml:"compareAll" mapstructure:"compareAll"`
	SchemaMatch            bool                `json:"schemaMatch" yaml:"schemaMatch" mapstructure:"schemaMatch"`
	UpdateTestMapping      bool                `json:"updateTestMapping" yaml:"updateTestMapping" mapstructure:"updateTestMapping"`
	DisableAutoHeaderNoise bool                `json:"disableAutoHeaderNoise" yaml:"disableAutoHeaderNoise" mapstructure:"disableAutoHeaderNoise"` // skip auto-noise for flaky headers (e.g. AWS SigV4)
	// AutoReplay marks the run as auto-replay: the pass that replays a test set
	// immediately after recording it, against the SAME application build.
	//
	// Deliberately a mode flag, not a single behaviour switch: auto-replay's
	// premise (app and recording are the same binary) invalidates a whole class
	// of leniency, and the k8s-proxy side already grades its failures by a
	// separate auto-replay rule. Today it disables the additive
	// response-schema auto-pass — that pass exists for the CI shape, where the
	// app is a NEWER build and a backward-compatible field addition is real API
	// evolution. Auto-replay cannot have grown a field, so an addition there is
	// nondeterminism. Left false so the CLI and cloud replay keep today's
	// behaviour; only the auto-replay caller opts in.
	AutoReplay bool `json:"autoReplay" yaml:"autoReplay" mapstructure:"autoReplay"`
	// LearnsNoise says this run learns noise from the misses it reads (the
	// enterprise auto-noise of an auto-replay or a sandbox's local replay):
	// the replay starts its agent settling reads (models.SetupOptions.
	// SettleReads), so a miss decided after the app answered its test (its own
	// client gave up first) is read with that test, not the next one, whose
	// differences it would let auto-noise learn. Set by the caller, never read
	// from keploy.yml.
	LearnsNoise bool `json:"-" yaml:"-" mapstructure:"-"`
	// Learn runs the learn step in this replay (design v14 §7.2, row L;
	// models.OutgoingOptions.Learn), under the proven switch: the agent pairs
	// a call no recorded mock answers exactly with the mock it drifted from,
	// and the replay writes what it learned onto the recording. Only record's
	// full round sets it, in memory: the round that replays the build that
	// was just recorded. Never read from keploy.yml or a flag, so a replay in
	// CI can never rewrite the recording it judges.
	Learn bool `json:"-" yaml:"-" mapstructure:"-"`
	// LearnPool lets the learn step pair the set's pool mocks too: only a
	// full record replaces the pool (models.OutgoingOptions.LearnPool).
	LearnPool bool `json:"-" yaml:"-" mapstructure:"-"`
	// ShareConcurrent shares, in this replay, the recordings made while
	// several tests' requests were open (models.Mapping.Groups) between those
	// tests, under the proven switch and beside Learn: each answers whichever
	// of them makes its call, at most once, and the set's end settles which
	// test made each (models.SetShares). Only the replay whose round pins
	// what it settles onto mappings.yaml sets it, in memory: keploy record's
	// full round, which its judging follows. Never read from keploy.yml or a
	// flag; every other replay serves each recording to the test that lists
	// it.
	ShareConcurrent bool `json:"-" yaml:"-" mapstructure:"-"`
	// LearnTests, when not nil, are the tests whose recordings the record has
	// just made: what the learn step learns is written onto their own mocks
	// only (and onto the pool's with LearnPool). A test that keeps its
	// previous recording keeps it as it is: the current build's drift against
	// an older build's recording is not non-determinism. nil writes onto
	// every mock (keploy record's auto-replay, whose sets were all just
	// recorded).
	LearnTests map[string]bool `json:"-" yaml:"-" mapstructure:"-"`
	// MockNoiseDetection / MockNoiseStrict are the canonical spelling; the
	// SchemaNoise* pair below is the previous one, kept so an existing
	// keploy.yml keeps working. NormalizeMockNoise reconciles them — read via
	// NoiseDetection() / NoiseStrict(), never off a field.
	MockNoiseDetection bool `json:"mockNoiseDetection" yaml:"mockNoiseDetection" mapstructure:"mockNoiseDetection"` // detect request-body fields that drift between recording and replay and persist them as field-path noise (req_body_noise) during auto-replay matching; available to any parser implementing the shared mock-noise adapter
	MockNoiseStrict    bool `json:"mockNoiseStrict" yaml:"mockNoiseStrict" mapstructure:"mockNoiseStrict"`          // replay-path enforcement: for a mock that already carries learned req_body_noise, match strictly — every request-body field must match except the learned-noise paths, so a non-noise drift fails the match
	// Deprecated: use MockNoiseDetection.
	SchemaNoiseDetection bool `json:"schemaNoiseDetection" yaml:"schemaNoiseDetection" mapstructure:"schemaNoiseDetection"` // detect request-body fields that drift between recording and replay and persist them as field-path noise (req_body_noise) during auto-replay matching; available to any parser implementing the shared schema-noise adapter
	// Deprecated: use MockNoiseStrict.
	SchemaNoiseStrict           bool          `json:"schemaNoiseStrict" yaml:"schemaNoiseStrict" mapstructure:"schemaNoiseStrict"`                                                   // replay-path enforcement: for a mock that already carries learned req_body_noise, match strictly — every request-body field must match except the learned-noise paths, so a non-noise drift fails the match. Left false on the auto-replay path so it can still learn noise leniently. Available to any parser implementing the shared schema-noise adapter.
	StrictFailure               bool          `json:"strictFailure" yaml:"strictFailure" mapstructure:"strictFailure"`                                                               // when true, a response-failing test (testPass=false) is marked FAILED even if the consumed mock set diverged from the recorded mapping. Default false keeps the demotion: response failures with mock-set mismatch are marked OBSOLETE, which says the recorded mapping may be stale, and such a test has no verdict (FailureInfo.MappingStale): its test set is not judged and keploy exits non-zero, never a silent pass; re-record, or run with --disable-mapping --update-test-mapping. Set true to surface every response divergence as a real test failure for CI gating; the per-test OBSOLETE label is replaced by FAILED but the mappingDiff (expected vs actual mocks, missing calls) is still written to the report for diagnostics.
	AssertDependencies          bool          `json:"assertDependencies" yaml:"assertDependencies" mapstructure:"assertDependencies"`                                                // when true, a per-test dependency the recording says this test exercised (a mapped, non-reusable-tier mock) that goes UNCONSUMED during replay fails the test: FAILED status, failed test set, non-zero exit. DEFAULT FALSE ON PURPOSE — today such a test passes when its response still matched, so defaulting this true would flip every existing suite red on upgrade (one whose response also failed is demoted to OBSOLETE and reported not judged, its test set not judged and keploy exiting non-zero: keploy-consumer-design-v2.md §5 false-pass row 0, "worker stops producing -> expected mock unconsumed -> OBSOLETE, exit 0, verified_green", closed). See also §7 slice 4. Independent of strictFailure: that flag only promotes a test whose RESPONSE also failed, so it cannot catch the response-matched-but-dependency-vanished case this flag exists for. Regardless of this flag the DepResult rows are always written and always rendered, so the missing dependency is visible in the report / JUnit / --format json either way, and they are the same size either way — this flag changes the verdict only, never what is persisted. CAVEAT on what "unconsumed" can prove: the per-test consumed-mock set is drained the moment the response comes back, so an outgoing call the app makes AFTER writing its response (audit write, analytics POST, cache set, async token refresh) is attributed to the NEXT test and reads as missing here. The signal is "not observed during this test's window", not "never made". PRECONDITIONS — the signal it keys off (an armed per-test mock mapping) is not computed unless ALL hold: instrument mode (`keploy test -c "<cmd>"`, not --base-path / remote-agent), mapping enabled (NOT test.disableMapping), and the test set has a usable mappings.yaml (re-record, or run once with --update-test-mapping, for test sets recorded before mappings existed). ELIGIBILITY — even with all of those, only PER-TEST tier mocks are asserted. Session/connection-tier mocks are excluded (recorded once at app boot, shared across every test, so a per-test presence assertion on them fails healthy tests at random) and so is DNS (non-deterministic resolution order). models.Mock.DeriveLifetime classifies an UNTAGGED HTTP / HTTP2 / Postgres / MySQL / Generic mock as session-tier, so a recording whose mocks carry no per-test tier tag has NOTHING eligible: every test is reported dependencies_checked=false (NOT CHECKED — not "checked and clean") and this flag cannot fail anything, with one WARN per test set naming that reason. SCOPE — streaming test cases (pkg.IsHTTPStreamingTestCase: server-sent events, NDJSON or multipart by their Content-Type, and application/stream+json under KEPLOY_PROVEN=1, or a text or binary body the recording kept as frames; never a response on its Transfer-Encoding alone) are exempt whatever the preconditions say: RunTestSet defers them to a second pass that populates no DepResult and never resolves a dependency verdict, so this flag cannot fail a streaming test. When a precondition fails, or a test set defers streaming test cases, the replayer logs one WARN per test set naming the reason, rather than reporting a green run for an assertion that never executed. COVERAGE TODAY, recorded here so it is a decision rather than a support-thread discovery: DeriveLifetime's kind fallback (rule 4) catches the untagged case and its lax-mode promotion (rule 5) catches EVERY non-canonical tag for the same kind list, so under default settings there is no tag value that makes an HTTP / HTTP2 / MySQL / Postgres / PostgresV2 / Generic mock per-test tier — measured across all 42 kind x tag combinations. Since only per-test tier is eligible, this flag cannot fail a test in an HTTP, MySQL, Postgres or Generic suite; it reaches the checked branch only for Mongo / Redis / gRPC-style recordings, or when KEPLOY_STRICT_MOCK_WINDOW is set to an enabling value (a disk-load-time env gate that StrictMockWindow below deliberately does NOT control — see the Scope note on laxKindFallbackDisabled in pkg/models/lifetime.go). For every other suite the flag is inert by construction and its only signal is the one WARN per test set. Widening that is a FOLLOW-UP and needs one of: the tier taggers emitting a canonical per-test tag for HTTP/Postgres/MySQL, or the lax kind fallback being disabled for newly-recorded test sets. Until one of those lands, release notes for this flag must say which recordings it actually covers.
	StrictMockWindow            bool          `json:"strictMockWindow" yaml:"strictMockWindow" mapstructure:"strictMockWindow"`                                                      // Strict containment: per-test (LifetimePerTest) mocks whose request timestamp falls outside the outer test window are DROPPED rather than promoted to the cross-test unfiltered pool, which eliminates cross-test mock bleed. Default TRUE now that every stateful-protocol recorder classifies mocks finely enough (session vs per-test for connection-alive commands, per-connection data mocks) that legitimate cross-test sharing is encoded as session/connection lifetime rather than implicit out-of-window reuse. Opt out by setting this to false in keploy.yaml, or export KEPLOY_STRICT_MOCK_WINDOW=0 at process start — the env var wins over config.
	KeepAppAlive                bool          `json:"keepAppAlive" yaml:"keepAppAlive" mapstructure:"keepAppAlive"`                                                                  // Start the user app ONCE on the outer errgroup at Start() time instead of restarting it per test-set. Skips the per-test-set RunApplication spawn + NotifyGracefulShutdown (reuses the existing serveTest gating) and skips the --delay wait on every test-set after the first (the app is already warm after the boundary). Matches the production globality autoreplay shape where a single user-app process serves every test-set back-to-back; required for cross-test-set bugs that need a long-lived TCP connection (asyncpg pool, JDBC HikariCP pool, etc.) to surface — see keploy/integrations#203 for the session-tier staleness case. Works for every cmdType that manages a user application (docker-compose, docker-run, docker-start, native); cmdType == Empty (no -c) short-circuits the one-shot spawn since there's nothing to manage. Default FALSE preserves the historical per-test-set restart behaviour.
	ConnectionPoolIdleRetention time.Duration `json:"connectionPoolIdleRetention,omitempty" yaml:"connectionPoolIdleRetention,omitempty" mapstructure:"connectionPoolIdleRetention"` // How long a per-connID connection-scoped mock pool survives without activity before the idle sweeper reclaims it. Default 5m — enough for HikariCP-style pooled connections bridging test boundaries without activity. Extend for long-running integration tests that may idle a connection between requests for more than 5 minutes; shorter values make the sweeper more aggressive at cost of potentially reclaiming active connections. Zero / negative reverts to the default.
	DisableStatefulMocks        bool          `json:"disableStatefulMocks" yaml:"disableStatefulMocks" mapstructure:"disableStatefulMocks"`                                          // Turn OFF cursor consumption of stateful data-plane mocks. Default FALSE (stateful on): repeated identical dependency requests are served successive recorded responses in record order, then saturate on the last, so a stateful sequence (a counter, a created-then-read row) replays as 1,2,3 instead of 1,1,1. Set true to restore the legacy "serve the first recorded response every time" behaviour. Only affects mocks classified ConsumeCursorSaturate (untagged/lax data-plane kinds, and HTTP mocks a recorder stated perTest); at one recorded response it is a no-op. For a recording that states lifetimes, a test's own HTTP recordings are then each served once, as other per-test mocks are, so a repeat beyond them misses; recordings no open test owns are served every time.
	DisableMockCorrelation      bool          `json:"disableMockCorrelation" yaml:"disableMockCorrelation" mapstructure:"disableMockCorrelation"`                                    // Turn OFF request→response echo correlation. Default FALSE (on): when the app mints a random value (UUID/nonce/idempotency key), sends it to a dependency, and the dependency echoes it back, replay captures the live request value and renders it into the served response instead of replaying the stale recorded value (a mismatch) or masking it as noise (which hides regressions). Set true to serve the recorded value. Only affects mocks carrying learned correlations.
	CmdUsed                     string        `json:"-" yaml:"-" mapstructure:"-"`                                                                                                   // Full command used for the test run (set at runtime)
	// SkipReasons is why a test the run skips is skipped: test set -> test case
	// -> reason. Set at run time by whatever fills IgnoredTests with a reason
	// (the proven model's verdicts gate, or a cloud replay skipping a test with
	// no mapping entry), never read from keploy.yml. The replayer writes it
	// into the IGNORED result's SkipReason, with the proven switch on or off.
	SkipReasons map[string]map[string]string `json:"-" yaml:"-" mapstructure:"-"`
	// SkipKinds names the kind of each skip SkipReasons gives a reason for, by
	// the same test set -> test case, so the run does not call a skip that is
	// no quarantine quarantined: models.SkipThisRunOnly for a test skipped for
	// this run only, models.SkipUntilRerecorded for one skipped until it is
	// recorded again. A skip it names no kind for is a quarantine
	// (models.SkipQuarantined). Set at run time, never read from keploy.yml,
	// and afresh each round by a caller that runs rounds, as SkipReasons is;
	// a kind for a test SkipReasons gives no reason for says nothing.
	SkipKinds map[string]map[string]models.SkipKind `json:"-" yaml:"-" mapstructure:"-"`
	// AllowEgress names what a replay may reach on the real network, by the
	// entries models.NormalizeAllowEgress accepts (models.AllowEgressDNS). What a
	// replay does not answer from its mocks otherwise stays inside the replay;
	// an entry keploy does not act on is refused at start.
	AllowEgress []string `json:"allowEgress" yaml:"allowEgress" mapstructure:"allowEgress"`
	// NeverExcuseHeaders lists header names that must never be excused when
	// absent on outgoing calls during replay even if a -javaagent was dropped
	// and the header was marked propagated at record time.
	NeverExcuseHeaders []string `json:"neverExcuseHeaders" yaml:"neverExcuseHeaders" mapstructure:"neverExcuseHeaders"`
}

// Report output formats for `keploy report --format`.
//
// ReportFormatJUnit and ReportFormatJSON are MACHINE formats: their stdout is
// a single document a tool parses (XML / NDJSON). Anything else keploy would
// otherwise print to stdout — the ANSI logo, the version line, zap records —
// has to move to stderr for those two, which is why they are named constants
// shared by the CLI (which decides that before the flag is validated) and by
// the report service (which decides what to emit).
const (
	ReportFormatText  = "text"
	ReportFormatJUnit = "junit"
	ReportFormatJSON  = "json"
)

// IsMachineReportFormat reports whether a --format value makes stdout a
// machine-readable document. The value is lower-cased and trimmed by the
// flag validator before it reaches config; callers that read the raw flag
// normalise it themselves.
func IsMachineReportFormat(format string) bool {
	switch format {
	case ReportFormatJUnit, ReportFormatJSON:
		return true
	}
	return false
}

type Report struct {
	SelectedTestSets map[string][]string `json:"selectedTestSets" yaml:"selectedTestSets" mapstructure:"selectedTestSets"`
	ShowFullBody     bool                `json:"showFullBody" yaml:"showFullBody" mapstructure:"showFullBody"`
	ReportPath       string              `json:"reportPath" yaml:"reportPath" mapstructure:"reportPath"`
	Summary          bool                `json:"summary" yaml:"summary" mapstructure:"summary"`
	TestCaseIDs      []string            `json:"testCaseIDs" yaml:"testCaseIDs" mapstructure:"testCaseIDs"`
	// Format is `keploy report --format`: "text" (default), "junit" or
	// "json" (NDJSON).
	//
	// BEHAVIOUR CHANGE, slice 4 (keploy-consumer-design-v2.md §7): this key is
	// HONOURED as of this release. Before it, ValidateFlags overwrote whatever
	// PreProcessFlags had loaded with an unconditional
	// cmd.Flags().GetString("format"), so the yaml / mapstructure key was
	// silently dead and a config saying `report: {format: junit}` still
	// produced a text report. A user who set it expecting it to work now gets
	// what they asked for, which is a stdout change on upgrade with no flag
	// passed. Configs written by `keploy config --generate` carry
	// `format: ""`, which still resolves to text.
	//
	// An explicitly passed --format always wins over this value; see
	// cli/provider.resolvedReportFormat.
	//
	// An INVALID value here is a WARN and a fall back to text, not an error:
	// the key was dead until this release, so anyone who set it wrong got no
	// feedback, and turning that into a hard exit 1 would break a command that
	// used to work with an error naming a flag the user never passed. An
	// invalid value passed on --format IS an error — the user asked for
	// something keploy cannot produce.
	Format string `json:"format" yaml:"format" mapstructure:"format"`
	// MaxItemBytes caps a single streamed test-result item read from a report
	// file in bytes. Zero falls through to the built-in default (128 MiB).
	// Env var KEPLOY_REPORT_MAX_ITEM_BYTES overrides this value when set.
	MaxItemBytes int64 `json:"maxItemBytes" yaml:"maxItemBytes" mapstructure:"maxItemBytes"`
}

type Globalnoise struct {
	Global    GlobalNoise     `json:"global" yaml:"global" mapstructure:"global"`
	Testsets  TestsetNoise    `json:"test-sets" yaml:"test-sets" mapstructure:"test-sets"`
	Endpoints []EndpointNoise `json:"endpoints,omitempty" yaml:"endpoints,omitempty" mapstructure:"endpoints"`
}

type EndpointNoise struct {
	Method string `json:"method,omitempty" yaml:"method,omitempty" mapstructure:"method"`
	Path   string `json:"path" yaml:"path" mapstructure:"path"`
	Body   Noise  `json:"body,omitempty" yaml:"body,omitempty" mapstructure:"body"`
	Header Noise  `json:"header,omitempty" yaml:"header,omitempty" mapstructure:"header"`
}

type ReplaceWith struct {
	Global   ReplaceWithMap            `json:"global" yaml:"global" mapstructure:"global"`
	TestSets map[string]ReplaceWithMap `json:"test-sets" yaml:"test-sets" mapstructure:"test-sets"`
}

type ReplaceWithMap struct {
	URL  map[string]string `json:"url" yaml:"url" mapstructure:"url"`
	Port map[uint32]uint32 `json:"port" yaml:"port" mapstructure:"port"`
}

// ProtocolSettings holds per-protocol configuration. Add new fields here
// to extend all protocols without changing the map structure.
type ProtocolSettings struct {
	Port uint32 `json:"port" yaml:"port" mapstructure:"port"`
}

// ProtocolConfig maps protocol names (e.g. "http", "sse", "grpc") to their
// settings. The map schema allows additional protocol names in the config
// without schema changes, but only protocols recognized by the application
// are currently used by the replay and protocol-handling logic.
type ProtocolConfig map[string]ProtocolSettings

type SelectedTests struct {
	TestSet string   `json:"testSet" yaml:"testSet" mapstructure:"testSet"`
	Tests   []string `json:"tests" yaml:"tests" mapstructure:"tests"`
}

type (
	Noise        map[string][]string
	GlobalNoise  map[string]map[string][]string
	TestsetNoise map[string]map[string]map[string][]string
)

func SetByPassPorts(conf *Config, ports []uint) {
	for _, port := range ports {
		conf.BypassRules = append(conf.BypassRules, models.BypassRule{
			Path: "",
			Host: "",
			Port: port,
		})
	}
}

// GetByPassPorts is the ports keploy passes through whole, in the kernel: the
// ports of the port-only bypassRules (no host, no path). The agent gets them as
// --pass-through-ports, and the kernel leaves every connect to them alone.
//
// A rule with a host or a path is not one of them. It names some of a port's
// calls, not all, so only keploy's proxy can tell them apart (an HTTP call's
// Host and path, a TLS connection's server name), and the proxy gets the rules
// themselves (OutgoingOptions.Rules). Before, every rule's port went to the
// kernel, so a rule for one host on port 443 passed every host's calls on 443
// through, unrecorded and unmocked.
func GetByPassPorts(conf *Config) []uint {
	var ports []uint
	for _, rule := range conf.BypassRules {
		if rule.Host == "" && rule.Path == "" && rule.Port != 0 {
			ports = append(ports, rule.Port)
		}
	}
	return ports
}

// CheckBypassRules refuses a bypassRule that keploy could not apply as it is
// written. One whose host or path is not a regular expression Go reads names
// no call, and the proxy would meet the error on each connection; the error
// names the rule and what is wrong with its pattern. And one with a host or a
// path on a port whose calls keploy's proxy reads
// with no host or path in them. Those are the mysqlPorts ports, pinned to the
// MySQL parser: MySQL names no host, and its TLS starts after the server's
// greeting, past the point where the proxy reads a server name. Such a rule
// would decide none of its port's calls, and passing them all through would
// pass through calls it does not name.
// The error names each such rule and the port-only rule that passes the whole
// port through.
//
// On any other port the protocol shows only in each connection, so the proxy
// says, once for each rule, when it meets a connection to the rule's port in
// which it can see no host or path, and passes it through (pkg/agent/proxy,
// bypassRulesUndecided).
func CheckBypassRules(conf *Config) error {
	mysql := make(map[uint]bool, len(conf.MysqlPorts))
	for _, p := range conf.MysqlPorts {
		mysql[uint(p)] = true
	}
	var broken []string
	for _, rule := range conf.BypassRules {
		for _, f := range []struct{ name, pattern string }{{"host", rule.Host}, {"path", rule.Path}} {
			if f.pattern == "" {
				continue
			}
			if _, err := regexp.Compile(f.pattern); err != nil {
				broken = append(broken, fmt.Sprintf("{host: %q, path: %q, port: %d}, whose %s is not a regular expression: %v", rule.Host, rule.Path, rule.Port, f.name, err))
			}
		}
	}
	if len(broken) > 0 {
		return fmt.Errorf("keploy cannot apply the bypassRules %s. A rule's host and path are regular expressions (Go's syntax): fix the pattern, or escape its special characters (a dot as \\.)", strings.Join(broken, "; "))
	}
	var bad []string
	for _, rule := range conf.BypassRules {
		if (rule.Host == "" && rule.Path == "") || !mysql[rule.Port] {
			continue
		}
		bad = append(bad, fmt.Sprintf("{host: %q, path: %q, port: %d}", rule.Host, rule.Path, rule.Port))
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("keploy cannot apply the bypassRules %s: their ports are in mysqlPorts, and a MySQL connection shows keploy no host or path to match them by. To pass every call to such a port through, use a rule with the port alone ({port: N}); to record or mock them, remove the rule", strings.Join(bad, ", "))
}

// SetSelectedTests selects the test sets testSets names for a run. A
// comma-separated flag keeps the space after each comma (-t "test-set-1,
// test-set-2", the help text's own example, gives " test-set-2"), so each name
// is trimmed, and a blank one is no name.
func SetSelectedTests(conf *Config, testSets []string) {
	conf.Test.SelectedTests = make(map[string][]string)
	for _, testSet := range TestSetNames(testSets) {
		conf.Test.SelectedTests[testSet] = []string{}
	}
}

// ParseShard parses a --shard value of the form i/n: the 0-based
// index i of the shard to run, out of n shards in total. The empty
// string is the disabled sentinel and returns (0, 0, nil). Anything
// malformed — missing or extra separators, non-numeric parts, a
// total below 1, or an index outside [0, n) — is an error.
func ParseShard(s string) (index, total int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, nil
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid shard %q: want the form i/n with exactly one slash (for example 0/4)", s)
	}
	index, err = strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid shard %q: index %q is not a number: %w", s, strings.TrimSpace(parts[0]), err)
	}
	total, err = strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid shard %q: total %q is not a number: %w", s, strings.TrimSpace(parts[1]), err)
	}
	if total < 1 {
		return 0, 0, fmt.Errorf("invalid shard %q: total must be at least 1", s)
	}
	if index < 0 || index >= total {
		return 0, 0, fmt.Errorf("invalid shard %q: index must be between 0 and %d", s, total-1)
	}
	return index, total, nil
}

// ShardOf returns which of total shards a test set belongs to: an
// FNV-1a hash of the set's name modulo total. The same name always
// lands in the same shard for a given total, on every machine and
// every run, and adding a differently-named set never moves an
// existing set between shards at a fixed total (only changing the
// total re-deals). total <= 0 yields 0.
func ShardOf(name string, total int) int {
	if total <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return int(h.Sum32() % uint32(total))
}

// TestSetNames is the test set names a flag's values give: each trimmed, the
// blank ones left out.
func TestSetNames(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func SetSelectedServices(conf *Config, services []string) {
	// string is "s1,s2" so i want to get s1,s2
	conf.Contract.Services = services
}

func SetSelectedContractTests(conf *Config, tests []string) {
	conf.Contract.Tests = tests
}

// SetSelectedTestSets selects the test sets testSets names for a report,
// trimmed as SetSelectedTests trims them.
func SetSelectedTestSets(conf *Config, testSets []string) {
	conf.Report.SelectedTestSets = make(map[string][]string)
	for _, testSet := range TestSetNames(testSets) {
		conf.Report.SelectedTestSets[testSet] = []string{}
	}
}

func SetSelectedTestsNormalize(conf *Config, value string) error {
	value = strings.TrimSpace(value)

	// No tests provided -> clear selection and return
	if value == "" {
		conf.Normalize.SelectedTests = nil
		return nil
	}

	// Split only on commas: each token represents one test-set specification.
	// Examples:
	//   "ts1, ts2:tc1 tc2" =>
	//      "ts1"
	//      "ts2:tc1 tc2"
	parts := strings.Split(value, ",")

	var selected []SelectedTests

	for _, part := range parts {
		spec := strings.TrimSpace(part)
		if spec == "" {
			continue
		}

		// Check if this spec has an explicit list of test cases, e.g. "ts2:tc1 tc2"
		idx := strings.Index(spec, ":")

		if idx != -1 {
			testSetName := strings.TrimSpace(spec[:idx])
			if testSetName == "" {
				return fmt.Errorf("invalid format (missing test set name): %q", spec)
			}

			testsPart := strings.TrimSpace(spec[idx+1:])
			var testCases []string
			if testsPart != "" {
				for _, tc := range strings.Fields(testsPart) {
					tc = strings.TrimSpace(tc)
					if tc != "" {
						testCases = append(testCases, tc)
					}
				}
			}

			selected = append(selected, SelectedTests{
				TestSet: testSetName,
				// Empty testCases slice means "all tests" in that test set.
				Tests: testCases,
			})
			continue
		}

		// No colon -> entire token is just the test-set name, implies "all tests in this set"
		selected = append(selected, SelectedTests{
			TestSet: spec,
			Tests:   []string{}, // empty slice => all tests in this test set
		})
	}

	conf.Normalize.SelectedTests = selected
	return nil
}
