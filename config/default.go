package config

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/models"
	yaml3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	"sigs.k8s.io/kustomize/kyaml/yaml/merge2"
	"sigs.k8s.io/kustomize/kyaml/yaml/walk"
)

// defaultConfig is a variable to store the default configuration of the Keploy CLI. It is not a constant because enterprise need update the default configuration.
var defaultConfig = fmt.Sprintf(`
# path is where Keploy keeps the keploy/ directory -- your recordings, mocks
# and reports. Empty means the directory you run in, which is also what -p
# defaults to. Set it to move the whole keploy/ tree somewhere else.
path: ""
storageFormat: "yaml"
appId: 0
appName: ""
command: ""
templatize:
  testSets: []
port: 0
proxyPort: 16789
incomingProxyPort: %d
dnsPort: 26789
debug: false
disableANSI: false
disableTele: false
generateGithubActions: false
containerName: ""
networkName: ""
buildDelay: 30
test:
  selectedTests: {}
  ignoredTests: {}
  globalNoise:
    global: {}
    test-sets: {}
  replaceWith:
    global: {}
    test-sets: {}
  delay: 5
  healthUrl: ""
  healthPath: ""
  healthScheme: ""
  healthPollTimeout: 3m
  disableAppReadyProbe: false
  host: "localhost"
  port: 0
  grpcPort: 0
  ssePort: 0
  protocol:
    http:
      port: 0
    sse:
      port: 0
    grpc:
      port: 0
  apiTimeout: 5
  skipCoverage: false
  coverageReportPath: ""
  ignoreOrdering: true
  mongoPassword: ""
  language: ""
  removeUnusedMocks: false
  fallBackOnMiss: false
  jacocoAgentPath: ""
  basePath: ""
  mocking: true
  disableLineCoverage: false
  updateTemplate: false
  mustPass: false
  maxFailAttempts: 5
  maxFlakyChecks: 1
  protoFile: ""
  protoDir: ""
  protoInclude: []
  compareAll: false
  updateTestMapping: false
  disableAutoHeaderNoise: false
  # strictMockWindow enforces cross-test bleed prevention. Per-test
  # (LifetimePerTest) mocks whose request timestamp falls outside the
  # outer test window are dropped rather than promoted across tests.
  #
  # Default TRUE now that every stateful-protocol recorder classifies
  # mocks finely enough (per-connection data mocks, session vs per-test
  # distinction for connection-alive commands) that legitimate cross-
  # test sharing is encoded as session/connection lifetime rather than
  # implicit out-of-window reuse. If an older recording relies on the
  # legacy lax behaviour, opt out with strictMockWindow: false here or
  # export KEPLOY_STRICT_MOCK_WINDOW=0 — the env var wins.
  strictMockWindow: true
  # allowEgress names what a replay may reach on the real network. A
  # replay's DNS query that no mock answers gets keploy's own answer. Only a
  # name the replay's own network owns goes to that network's resolver: in
  # docker, a container, compose service or alias name docker's resolver
  # holds for the replay's networks (keploy lists them); in a cluster, a
  # name under the cluster domain. Those resolvers send every other name,
  # single-label ones included, to the host's and public resolvers, and
  # docker's resolver sends every query type but A, AAAA and MX of its own
  # names there too, so keploy answers those itself. Add "dns" to forward
  # every miss to the host's and public resolvers.
  allowEgress: []
record:
  recordTimer: 0s
  filters: []
  # Skip recording successful GET/HEAD web static asset responses (CSS, JS, fonts, images, audio, video).
  ignoreStaticAssets: false
  # Leave each test case's client_addr (the caller's ip:port) out of the
  # test files. The app is still shown its real caller while it is recorded.
  omitClientAddr: false
  sync: false
  memoryLimit: 0
  testCaseNaming: descriptive
  # upstreamTls controls whether keploy authenticates the REAL upstream
  # server when it dials out on your application's behalf. Being a TLS
  # MITM constrains only the app-facing leg; the upstream leg is an
  # ordinary Go TLS client, so verification needs no extra CA bundle.
  upstreamTls:
    # Off by default because keploy must never be stricter than the app
    # it records: an app using sslmode=require / tls=skip-verify chose
    # not to authenticate its upstream, and verifying on its behalf
    # would refuse connections the app would have made. The failure is
    # also silent — a dest-side handshake error falls through to raw
    # passthrough, so the app keeps working while the mock is dropped.
    # Turn this on when the recording itself is security-relevant.
    verify: false
    # Optional PEM file of extra trust anchors, appended to the system
    # pool when verify is true. Use it for private/internal CAs. The
    # path is resolved on the AGENT's filesystem, which for docker/k8s
    # runs is not the host's.
    caCert: ""
  # recordBuffer tunes the per-connection recording queue. Touch only
  # if you see "mock incomplete" warnings (reason: per_conn_cap) in
  # the agent logs. Env vars KEPLOY_RECORD_MAX_MEMORY_PER_CONN,
  # KEPLOY_RECORD_QUEUE_SIZE, KEPLOY_RECORD_CONSUMER_STALL_GRACE and
  # KEPLOY_RECORD_HALF_CLOSE_GRACE
  # override these values.
  recordBuffer:
    # Bytes. 67108864 = 64 MiB. Zero falls through to the built-in
    # default. Bump for workloads with large responses (e.g. >10 MB
    # query results).
    maxMemoryPerConnection: 67108864
    # Number of chunk slots (~32 KiB each) in the recorder-to-parser
    # hand-off channel. Zero falls through to the built-in default.
    # This does not bound how much the recorder buffers, so raising it
    # will not stop per_conn_cap drops — raise maxMemoryPerConnection.
    queueSize: 1024
    # How long a closing connection waits on a parser that has stopped
    # draining before abandoning the chunks still queued for it. Bounds
    # stalled time, not elapsed time, and is only consulted after close —
    # a healthy connection never pays it. Zero falls through to the
    # built-in default (2s).
    consumerStallGrace: 2s
    halfCloseGrace: 10s
async:
    lanes: []
configPath: ""
bypassRules: []
# MySQL is detected automatically on any port: at record time keploy
# reads the server's handshake to identify it, and at replay time it
# recalls the port from the recorded mocks. You normally do not need to
# configure anything here.
#
# mysqlPorts pins ports to the MySQL parser, skipping detection for
# them. The built-in 3306 and 4000 are only a hint: a connection there
# whose client speaks first (HTTP to a service on 4000) is relayed as
# that protocol. A listed port is pinned: an HTTP service on a port
# listed here gets no answer, so list only ports that serve MySQL. A
# list here replaces the built-in 3306 and 4000, so keep those you use.
# List a port when replay reaches MySQL at an endpoint that
# moved since the recording and is neither the container nor the host
# the recording reached MySQL at — another port of this machine
# (localhost, or any address of its own), or of the Docker host at
# the container's gateway (172.17.0.1 on Docker's default bridge),
# always needs listing; keploy's miss or warning names the port — or
# alongside disableMysqlAutoDetect.
mysqlPorts: []
# Set to true to turn detection off and go back to matching mysqlPorts
# strictly. MySQL on any other port will then hang its handshake, and
# 3306 and 4000 (or the ports listed) are pinned to MySQL again.
disableMysqlAutoDetect: false
# During replay, keploy serves recorded MySQL mocks on a port the
# recording never saw when the connection reaches the container the
# recording reached MySQL in, or the host it reached it on (other than
# this machine, or the Docker host at the container's gateway) with the
# port moved: refusing would leave the app waiting for a greeting only
# keploy can send. Any other moved endpoint, another localhost port
# among them, needs its port in mysqlPorts. Set to true if a non-MySQL
# dependency on that host is being misread as MySQL; unlike
# disableMysqlAutoDetect this keeps record-time detection on.
disableMysqlEndpointDrift: false
# During replay, a PostgreSQL query that matches no recording on its
# parameter types and values is served its recordings in record order (the
# time-slice fallback, which checks only how many parameters it has and
# their formats). Set to true to make such a query a miss instead, when a
# query recorded with other values could get another call's rows.
# KEPLOY_PG_V3_TIMESLICE_COHORT=0 turns it off too; either one does.
disablePgTimeSliceCohort: false
disableMapping: false
mock:
  name: "default"
  onMiss: "fail"
  # Record the app's incoming requests and responses as test cases alongside the mocks, once the app's
  # port is given with --pass-through-ports <app port>; without it none are recorded. Turn off with --record-requests=false.
  recordRequests: true
  strict: false
  local: false
  recordTimer: 0s
  # Log one line per mock the first time it is served, so a client driving
  # keploy can show which dependency calls were answered from the set while the
  # run is still going. Off by default: the lines are for a machine reading the
  # output, not a human watching a terminal.
  emitMockEvents: false
  # Fail a replay whose test run covered less than this percentage of the
  # code, read from the coverage report the test command writes (go test
  # -coverprofile, lcov, Cobertura, JaCoCo). A run that writes no report fails
  # the floor rather than passing it unmeasured. 0 turns it off.
  minCoverage: 0
  # The coverage report the test command writes, when it is not a default
  # location (coverage.out, coverage/lcov.info, coverage.xml, jacoco.xml, ...).
  coverageReport: ""
contract:
  driven: "consumer"
  mappings:
    servicesMapping: {}
    self: "s1"
  services: []
  tests: []
  path: ""
  # VirtualCPR source for contract downloads. Relative paths are resolved from
  # the working directory. An empty value uses ../VirtualCPR.
  virtualCPRPath: ""
  download: false
  generate: false
inCi: false
report:
  # format is how "keploy report" prints a test report: "text", or "junit" for
  # a CI system that consumes JUnit XML. --format overrides it per run.
  format: "text"
  # maxItemBytes caps a single streamed test-result item read from a report
  # file in bytes. Zero falls through to the built-in default (128 MiB).
  # Env var KEPLOY_REPORT_MAX_ITEM_BYTES overrides this value when set.
  maxItemBytes: 0
`, models.DefaultIncomingProxyPort)

func GetDefaultConfig() string {
	return defaultConfig
}

func SetDefaultConfig(cfgStr string) {
	defaultConfig = cfgStr
}

const InternalConfig = `
enableTesting: false
keployContainer: "keploy-v3"
keployNetwork: "keploy-network"
inDocker: false
cmdType: "native"
`

func New() *Config {
	// merge default config with internal config
	mergedConfig, err := Merge(defaultConfig, InternalConfig)
	if err != nil {
		panic(err)
	}
	config := &Config{}
	err = yaml3.Unmarshal([]byte(mergedConfig), config)
	if err != nil {
		panic(err)
	}
	// Defaults for fields whose Go zero value is not the desired default.
	// EnableIPv6Redirect defaults to true so ::1 traffic is redirected to
	// the proxy on modern Linux distros where glibc resolves localhost to
	// ::1 first. Setting it false in config is the opt-in rollback knob.
	config.Agent.EnableIPv6Redirect = true
	return config
}

func Merge(srcStr, destStr string) (string, error) {
	return mergeStrings(srcStr, destStr, false, yaml.MergeOptions{})
}

// Reference: https://github.com/kubernetes-sigs/kustomize/blob/537c4fa5c2bf3292b273876f50c62ce1c81714d7/kyaml/yaml/merge2/merge2.go#L24
// VisitKeysAsScalars is set to true to enable merging comments.
// inferAssociativeLists is set to fasle to disable merging associative lists.
func mergeStrings(srcStr, destStr string, infer bool, mergeOptions yaml.MergeOptions) (string, error) {
	src, err := yaml.Parse(srcStr)
	if err != nil {
		return "", err
	}

	dest, err := yaml.Parse(destStr)
	if err != nil {
		return "", err
	}

	result, err := walk.Walker{
		Sources:               []*yaml.RNode{dest, src},
		Visitor:               merge2.Merger{},
		InferAssociativeLists: infer,
		VisitKeysAsScalars:    true,
		MergeOptions:          mergeOptions,
	}.Walk()
	if err != nil {
		return "", err
	}

	return result.String()
}
