// Package provider provides functionality for the keploy provider.
package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/tools"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/log"
	"go.keploy.io/server/v3/utils/pathsafe"
	"go.uber.org/zap"
)

func LogExample(example string) string {
	return fmt.Sprintf("Example usage: %s", example)
}

var CustomHelpTemplate = `
{{if .Example}}Examples:
{{.Example}}
{{end}}
{{if .HasAvailableSubCommands}}Guided Commands:{{range .Commands}}{{if .IsAvailableCommand}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}
{{end}}
{{if .HasAvailableFlags}}Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}
{{end}}
Use "{{.CommandPath}} [command] --help" for more information about a command.
`

var WithoutexampleOneClickInstall = `
Note: If installed keploy without One Click Install, use "keploy example --customSetup true"
`
var Examples = `
Golang Application
	Record:
	keploy record -c "/path/to/user/app/binary"

	Test:
	keploy test -c "/path/to/user/app/binary" --delay 10

Node Application
	Record:
	keploy record -c "npm start --prefix /path/to/node/app"

	Test:
	keploy test -c "npm start --prefix /path/to/node/app" --delay 10

Java
	Record:
	keploy record -c "java -jar /path/to/java-project/target/jar"

	Test:
	keploy test -c "java -jar /path/to/java-project/target/jar" --delay 10

Docker
	Alias:
	alias keploy='sudo docker run --name keploy-ebpf --privileged --pid=host -it -v $(pwd):$(pwd) -w $(pwd) -v /sys/fs/cgroup:/sys/fs/cgroup
	-v /sys/kernel/debug:/sys/kernel/debug -v /sys/fs/bpf:/sys/fs/bpf -v /sys/fs/bpf:/run/keploy/host-bpffs -v /var/run/docker.sock:/var/run/docker.sock --rm ghcr.io/keploy/keploy'

	Record:
	keploy record -c "docker run -p 8080:8080 --name <containerName> --network <networkName> <applicationImage>" --buildDelay 60

	Test:
	keploy test -c "docker run -p 8080:8080 --name <containerName> --network <networkName> <applicationImage>" --delay 10 --buildDelay 60

Note: On Linux, Keploy may prompt for sudo password when elevated privileges are required for eBPF operations.
`

var ExampleOneClickInstall = `
Golang Application
	Record:
	keploy record -c "/path/to/user/app/binary"

	Test:
	keploy test -c "/path/to/user/app/binary" --delay 10

Node Application
	Record:
	keploy record -c "npm start --prefix /path/to/node/app"

	Test:
	keploy test -c "npm start --prefix /path/to/node/app" --delay 10

Java
	Record:
	keploy record -c "java -jar /path/to/java-project/target/jar"

	Test:
	keploy test -c "java -jar /path/to/java-project/target/jar" --delay 10

Docker
	Record:
	keploy record -c "docker run -p 8080:8080 --name <containerName> --network <networkName> <applicationImage>" --buildDelay 60

	Test:
	keploy test -c "docker run -p 8080:8080 --name <containerName> --network <networkName> <applicationImage>" --delay 1 --buildDelay 60
`

var RootCustomHelpTemplate = `{{.Short}}

Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasAvailableSubCommands}}

Available Commands:{{range .Commands}}{{if .IsAvailableCommand}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableFlags}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableLocalFlags}}

Guided Commands:{{range .Commands}}{{if and (not .IsAvailableCommand) (not .Hidden)}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}

Examples:
{{.Example}}

Use "{{.CommandPath}} [command] --help" for more information about a command.{{end}}
`

var RootExamples = `
  Record:
	keploy record -c "docker run -p 8080:8080 --name <containerName> --network keploy-network <applicationImage>" --container-name "<containerName>" --buildDelay 60

  Test:
	keploy test -c "docker run -p 8080:8080 --name <containerName> --network keploy-network <applicationImage>" --delay 10 --buildDelay 60

  Config:
	keploy config --generate -p "/path/to/localdir"
`

// The command lines keploy prints, as "Example:" hints, for a user to copy.
// Every one must be a command line keploy accepts: cli's
// TestEveryPrintedExampleIsACommandLineKeployAccepts parses each against the
// command it names, together with RootExamples, Examples,
// ExampleOneClickInstall and every command's own Example text.
//
// None of the record lines has --delay. `keploy record` has had no --delay
// since v2.1.0 (#1684 registered it on `keploy test` only; before that,
// record read it only to pass it on when it re-ran keploy in docker, and never
// waited on it): record starts the application and captures the calls that
// reach it, and fires none of its own, so it has nothing to wait for. These
// hints went on printing `--delay 6`, and the docs and samples copied it, so
// the first command a new user ran ended in `unknown flag: --delay`. A docker
// run command names its container (--name), which keploy reads the container
// from; a compose one cannot, so a compose line passes --container-name,
// without which keploy refuses it.
const (
	RecordDockerExample = `keploy record -c "docker run -p 8080:8080 --name myContainerName --network myNetworkName myApplicationImageName"`
	TestDockerExample   = `keploy test -c "docker run -p 8080:8080 --name myContainerName --network myNetworkName myApplicationImageName" --delay 6`
)

// NativeExample is the `keploy <command>` line (record or test) for an
// application keploy starts natively, the way the user starts it.
func NativeExample(command string) string {
	return "keploy " + command + ` -c "./myApp serve"`
}

// RecordExample is the `keploy record` command line to show a user whose
// application is started the way cmdType says.
func RecordExample(cmdType utils.CmdType) string {
	switch cmdType {
	case utils.DockerCompose:
		return ComposeExample("record")
	case utils.DockerRun, utils.DockerStart:
		return RecordDockerExample
	default:
		return NativeExample("record")
	}
}

// DockerExample is the docker run command line to show a user of `keploy
// <command>` (record or test): a hint printed for both must not hand the user
// of one the other command.
func DockerExample(command string) string {
	if command == "record" {
		return RecordDockerExample
	}
	return TestDockerExample
}

// ComposeExample is the `keploy <command>` line (record or test) for an
// application docker compose starts.
func ComposeExample(command string) string {
	return "keploy " + command + ` -c "docker compose up" --container-name myContainerName`
}

// DelayExample is the `keploy test` line, raising --delay, that keploy shows
// when it runs in docker, where it starts the application as a container: a
// compose line for an application docker compose starts, a docker run line
// for any other.
func DelayExample(cmdType utils.CmdType) string {
	if cmdType == utils.DockerCompose {
		return ComposeExample("test") + " --delay 6"
	}
	return TestDockerExample
}

// BuildDelayExample is the `keploy <command>` line (record or test) that
// gives a compose build longer than the default to finish.
func BuildDelayExample(command string) string {
	return "keploy " + command + ` -c "docker compose up --build" --container-name myContainerName --buildDelay 35`
}

var VersionTemplate = `{{with .Version}}{{printf "Keploy %s" .}}{{end}}{{"\n"}}`
var IsConfigFileFound = true

// ConfigFile is the keploy.yml PreProcessFlags read, "" when it found none.
var ConfigFile string

type CmdConfigurator struct {
	logger *zap.Logger
	cfg    *config.Config
	// configRead is set once PreProcessFlags has filled cfg from the flags
	// and keploy.yml. Only then is DisableTele the user's answer: a command
	// that runs ValidateFlags alone (config) holds the default.
	configRead bool
}

// pinProvenSwitch is what the agent's --proven flag decides: the agent's
// switch, pinned on or off from the flag (provenswitch.Pin). A variable only so
// a test can see the call without pinning the switch for the rest of its
// process, since a pin cannot be undone; a test pins this default.
var pinProvenSwitch = provenswitch.Pin

// setDockerHost is what the agent's --docker-host flag decides: the Docker
// endpoint its container keys are resolved through. A variable so a test can
// see the call.
var setDockerHost = containerkey.SetDockerHost

// setExactViewVerify is what the agent's --exact-view-verify flag decides: the
// exact view's verify mode (proxy.SetExactViewVerify). A variable so a test can
// see the call without turning the mode on for the rest of its process.
var setExactViewVerify = proxy.SetExactViewVerify

// usePushedContainers is what a docker-mode agent does at start under the
// proven switch: it has no Docker socket, so it names container destinations
// from the list its keploy CLI pushes. A variable so a test can see the call.
var usePushedContainers = containerkey.UsePushed

func NewCmdConfigurator(logger *zap.Logger, config *config.Config) *CmdConfigurator {
	return &CmdConfigurator{
		logger: logger,
		cfg:    config,
	}
}

func (c *CmdConfigurator) AddFlags(cmd *cobra.Command) error {
	//sets the displayment of flag-related errors
	cmd.SilenceErrors = true
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		// Through the logger's sink, not color.Red's own os.Stdout. This is an
		// error path with a non-zero exit, so nothing downstream would parse
		// the corrupted document anyway — but the stdout/stderr split is only
		// one mechanism if every writer honours it, and a suppression list
		// that each new console print has to remember to join is exactly how
		// `--format json|junit` came to print the logo over its own NDJSON.
		PrintLogo(log.PrimarySink(), true)
		// "%s\n\n" reproduces color.Red's own trailing newline plus the
		// fmt.Println() that used to follow it, so the rendered text is
		// unchanged — only its destination moved.
		fmt.Fprintf(log.PrimarySink(), "%s\n\n", color.RedString("❌ error: %v", err))
		return err
	})

	//add flags
	var err error
	cmd.Flags().SetNormalizeFunc(aliasNormalizeFunc)
	cmd.Flags().String("configPath", ".", "Path to the local directory where keploy configuration file is stored")

	// `keploy mock record` / `keploy mock replay` — the subcommands are named
	// "record"/"replay" so they would otherwise fall into the record/test flag
	// branch (or the default error). Intercept them here.
	if cmd.Parent() != nil && cmd.Parent().Name() == "mock" {
		return c.addMockFlags(cmd)
	}

	switch cmd.Name() {
	case "generate", "download":
		cmd.Flags().StringSliceP("services", "s", c.cfg.Contract.Services, "Specify the services for which to generate/download contracts")
		cmd.Flags().StringSliceP("tests", "t", c.cfg.Contract.Tests, "Specify the tests for which to generate/download contracts")
		cmd.Flags().StringP("path", "p", ".", "Specify the path to generate/download contracts")
		if cmd.Name() == "download" { // for downloading contracts
			cmd.Flags().String("driven", c.cfg.Contract.Driven, "Specify the path to download contracts")
		}

	case "update", "export", "import", "doctor":
		return nil
	case "postman":
		cmd.Flags().StringP("path", "p", "", "Specify the path to the postman collection")
		cmd.Flags().String("base-path", c.cfg.Test.BasePath, "basePath to hit the server while importing keploy tests from postman collection with no response in the collection")
	case "normalize":
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks/reports are stored")
		cmd.Flags().String("test-run", "", "Test Run to be normalized")
		cmd.Flags().String("tests", "", "Test Sets to be normalized")
		cmd.Flags().Bool("allow-high-risk", false, "Allow normalization of high-risk test failures")
	case "config":
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated config is stored")
		cmd.Flags().Bool("generate", false, "Generate a new keploy configuration file")
		// The overwrite consent, as a flag. Without one, the only way past
		// the "it already exists" prompt was to answer it -- and in CI there
		// is nobody to answer, so `config --generate` quietly wrote nothing
		// and exited 0. Named to match `config defaults -o FILE --force`.
		cmd.Flags().Bool("force", false, "Overwrite an existing keploy.yml without asking")
	case "templatize":
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks are stored")
		cmd.Flags().StringSliceP("testsets", "t", c.cfg.Templatize.TestSets, "Testsets to run e.g. --testsets \"test-set-1, test-set-2\"")
	case "record", "test":
		if cmd.Parent() != nil && cmd.Parent().Name() == "contract" {
			cmd.Flags().StringSliceP("services", "s", c.cfg.Contract.Services, "Specify the services for which to generate contracts")
			cmd.Flags().StringP("path", "p", ".", "Specify the path to generate contracts")
			cmd.Flags().Bool("download", true, "Specify whether to download contracts or not")
			cmd.Flags().Bool("generate", true, "Specify whether to generate schemas for the current service or not")
			cmd.Flags().String("driven", c.cfg.Contract.Driven, "Specify the driven flag to validate contracts")
			return nil
		}

		cmd.Flags().Bool("sync", c.cfg.Record.Synchronous, "Synchronous recording of testcases")
		// `keploy record` needs --disable-mapping locally so the host
		// CLI has an explicit override path. The resolved host value is
		// forwarded to the spawned agent (docker / k8s sidecar / native
		// subprocess) via the --disable-mapping arg the orchestrator
		// appends. Without this flag here, the host can only inherit
		// the value from keploy.yml or fall back to the default in
		// config/default.go (mapping enabled). That's fine for fresh
		// installs but leaves operators with no way to flip the value
		// at runtime when an existing keploy.yml has it set the wrong
		// way for their session. Mirrors the same flag on the `agent`
		// and `test` subcommands.
		// Gated on cmd.Name() == "record" — the parent case-block also
		// covers `test`, which already registers its own
		// --disable-mapping flag; double registration on the same
		// cobra cmd panics with "flag redefined: disable-mapping".
		if cmd.Name() == "record" {
			cmd.Flags().Bool("disable-mapping", c.cfg.DisableMapping, "Disable test-mock mapping production during record")
		}
		cmd.Flags().Bool("global-passthrough", false, "Allow all outgoing calls to be mocked if set to true")
		cmd.Flags().Bool("disable-handshake-hold", false, "Accept every outgoing connection at once instead of holding its handshake until the real destination answers (a refused or unreachable dependency then reads as EOF, not a connect error)")
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks are stored")
		cmd.Flags().Uint32("proxy-port", c.cfg.ProxyPort, "Port used by the Keploy proxy server to intercept the outgoing dependency calls")
		cmd.Flags().Uint16("incoming-proxy-port", c.cfg.IncomingProxyPort, "Port used by the Keploy proxy server to intercept the incoming dependency calls")
		cmd.Flags().Uint32("server-port", c.cfg.ServerPort, "Port used by the Keploy Agent server to intercept traffic")
		cmd.Flags().Uint32("dns-port", c.cfg.DNSPort, "Port used by the Keploy DNS server to intercept the DNS queries")
		cmd.Flags().StringP("command", "c", c.cfg.Command, "Command to start the user application")
		cmd.Flags().String("cmd-type", c.cfg.CommandType, "Type of command to start the user application (native/docker-run/docker-start/docker-compose)")
		cmd.Flags().Uint64P("build-delay", "b", c.cfg.BuildDelay, "User provided time to wait docker container build")
		cmd.Flags().String("container-name", c.cfg.ContainerName, "Name of the application's docker container")
		cmd.Flags().StringP("network-name", "n", c.cfg.NetworkName, "Name of the application's docker network")
		cmd.Flags().UintSlice("pass-through-ports", config.GetByPassPorts(c.cfg), "Ports to bypass the proxy server and ignore the traffic")
		// ValidateFlags adds these ports to bypassRules. record.passThroughPorts,
		// the key of the flag's own name, holds telemetry rules.
		if err := cmd.Flags().SetAnnotation("pass-through-ports", utils.ConfigKeyAnnotation, []string{"bypassRules"}); err != nil {
			return err
		}
		cmd.Flags().String("app-name", c.cfg.AppName, "Name of the user's application")
		_ = cmd.Flags().MarkDeprecated("app-id", "DEPRECATED: was used for unique name for the user's application")
		cmd.Flags().Bool("generate-github-actions", c.cfg.GenerateGithubActions, "Generate Github Actions workflow file")
		cmd.Flags().String("keploy-container", c.cfg.KeployContainer, "Keploy server container name")
		cmd.Flags().Bool("in-ci", c.cfg.InCi, "is CI Running or not")

		// add rest of the uncommon flags for record and test commands
		c.AddUncommonFlags(cmd)

	case "report":
		cmd.Flags().StringSliceP("test-sets", "t", utils.Keys(c.cfg.Test.SelectedTests), "Testsets to report e.g. --testsets \"test-set-1, test-set-2\"")
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks are stored")
		cmd.Flags().StringP("report-path", "r", "", "Absolute path to a report file")
		cmd.Flags().Bool("full", false, "Show full diffs (colorized for JSON) instead of compact table diff")
		cmd.Flags().Bool("summary", false, "Print only the summary of the test run (optionally restrict with --test-sets)")
		cmd.Flags().StringSlice("test-case", nil, "Filter to specific test case IDs (repeat or comma-separated). Alias: --tc")
		cmd.Flags().String("format", "text", "Output format for test report: text (default), junit, or json. json emits NDJSON — one JSON object per test result, machine-readable, with a stable schema_version. junit and json write their document to stdout and every log line to stderr, so `keploy report --format json | jq` parses. Also settable as `report.format` in keploy.yml (this flag wins); an invalid value in the config is warned about and falls back to text, an invalid value on this flag is an error. Distinct from the global --json (whole-report blob) and from --storage-format (on-disk serialization).")
	case "diff":
		cmd.Flags().String("run1", "", "First test run ID to compare")
		cmd.Flags().String("run2", "", "Second test run ID to compare")
		cmd.Flags().StringSliceP("test-sets", "t", utils.Keys(c.cfg.Test.SelectedTests), "Test-sets to compare e.g. --test-sets \"test-set-1, test-set-2\"")
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks are stored")
	case "sanitize":
		cmd.Flags().StringSliceP("test-sets", "t", utils.Keys(c.cfg.Test.SelectedTests), "Testsets to sanitize e.g. -t \"test-set-1, test-set-2\"")
		cmd.Flags().StringP("path", "p", ".", "Path to local directory where generated testcases/mocks are stored")

	case "keploy":
		cmd.PersistentFlags().Bool("debug", c.cfg.Debug, "Run in debug mode")
		cmd.PersistentFlags().Bool("disable-tele", c.cfg.DisableTele, "Run in telemetry mode")
		cmd.PersistentFlags().Bool("disable-ansi", c.cfg.DisableANSI, "Disable ANSI color in logs")
		cmd.PersistentFlags().String("storage-format", c.cfg.StorageFormat, "Serialization format for testcases/mocks/reports/mappings: yaml (default) or json")
		cmd.PersistentFlags().Bool("json", c.cfg.JSONOutput, "Print output in JSON format")
		err = cmd.PersistentFlags().MarkHidden("disable-tele")
		if err != nil {
			errMsg := "failed to mark telemetry as hidden flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		cmd.PersistentFlags().Bool("enable-testing", c.cfg.EnableTesting, "Enable testing keploy with keploy")
		err = cmd.PersistentFlags().MarkHidden("enable-testing")
		if err != nil {
			errMsg := "failed to mark enableTesting as hidden flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
	case "agent":
		cmd.Flags().Bool("is-docker", c.cfg.Agent.IsDocker, "Flag to check if the application is running in docker")
		if cmd.Flags().Lookup("debug-file") == nil {
			cmd.Flags().Bool("debug-file", false, "Write this run's DEBUG log to the file KEPLOY_DEBUG_FILE names (--debug does it too)")
			if err := cmd.Flags().MarkHidden("debug-file"); err != nil {
				c.logger.Debug("failed to hide the debug-file flag", zap.Error(err))
			}
		}
		cmd.Flags().Uint32("port", c.cfg.Agent.AgentPort, "Port used by the Keploy agent to communicate with Keploy's clients")
		cmd.Flags().Uint32("client-pid", 0, "must be provided (pid of the keploy client process; the launcher passes os.Getpid())")
		cmd.Flags().String("client-pid-ns", "", "The pid namespace the keploy client runs in, beside --client-pid (set by keploy itself)")
		if err := cmd.Flags().MarkHidden("client-pid-ns"); err != nil {
			c.logger.Debug("failed to hide the client-pid-ns flag", zap.Error(err))
		}
		// Read before the command line is parsed, by log.New, which opens the
		// log; registered so that parsing accepts it.
		cmd.Flags().String(log.ClientLogFileFlag, "", "The keploy client's log, which the agent appends its lines to (set by keploy itself)")
		if err := cmd.Flags().MarkHidden(log.ClientLogFileFlag); err != nil {
			c.logger.Debug("failed to hide the "+log.ClientLogFileFlag+" flag", zap.Error(err))
		}
		// Only the PATH travels here. The token itself stays in a 0600 file,
		// because argv is world-readable through /proc/<pid>/cmdline and `ps`,
		// and the local users that would read it there are the ones this token
		// exists to keep out of the control plane.
		cmd.Flags().String("token-file", "", "path to the file holding this session's agent control-plane token (set by the keploy client)")
		cmd.Flags().String("teardown-progress-file", "", "path the agent reports its teardown progress to once it is stopped (set by the keploy client; utils.ReportTeardownProgress)")
		cmd.Flags().Uint32("proxy-port", c.cfg.Agent.ProxyPort, "Port used by the Keploy proxy server to intercept the outgoing dependency calls")
		cmd.Flags().Uint16("incoming-proxy-port", c.cfg.Agent.IncomingProxyPort, "Port used by the Keploy proxy server to intercept the incoming dependency calls")
		cmd.Flags().Uint32("dns-port", c.cfg.Agent.DnsPort, "Port used by the Keploy DNS server to intercept the DNS queries")
		cmd.Flags().Bool("enable-testing", c.cfg.Agent.EnableTesting, "Enable testing keploy with keploy")
		cmd.Flags().String("mode", string(c.cfg.Agent.Mode), "Mode of operation for Keploy (record or test)")
		cmd.Flags().Bool("sync", c.cfg.Agent.Synchronous, "Synchronous recording of testcases")
		// Mirrors the root-level --disable-mapping switch so that the
		// docker-compose / k8s sidecar agent (which reads its config
		// from CLI args, not from the host's keploy.yml — the config
		// directory isn't bind-mounted into the agent container) can
		// honour the operator's choice and gate ResolveRange's
		// TestMockMapping emission accordingly.
		cmd.Flags().Bool("disable-mapping", c.cfg.DisableMapping, "Disable test-mock mapping production during synchronous record")
		cmd.Flags().Int("enable-sampling", c.cfg.Agent.EnableSampling, "Enable sampling of testcases recording")
		cmd.Flags().Lookup("enable-sampling").NoOptDefVal = "5"
		cmd.Flags().Uint64("memory-limit", c.cfg.Agent.MemoryLimit, "Memory limit for the keploy-agent container in MB")
		cmd.Flags().Bool("global-passthrough", c.cfg.Agent.GlobalPassthrough, "Allow all outgoing calls to be mocked if set to true")
		cmd.Flags().StringSlice("allow-egress", c.cfg.Agent.AllowEgress, "What a replay may reach on the real network, forwarded from keploy test's test.allowEgress")
		cmd.Flags().Bool("disable-handshake-hold", c.cfg.Agent.DisableHandshakeHold, "Accept every outgoing connection at once instead of holding its handshake until the real destination answers")
		cmd.Flags().Bool("capture-packets", c.cfg.Agent.CapturePackets, "Capture raw network packets on the proxy ports and write a pcap file into each test-set directory")
		cmd.Flags().Bool("opportunistic-tls-intercept", c.cfg.Agent.OpportunisticTLSIntercept, "Sniff and hijack TLS connections in passthrough mode; the captured pcap is decryptable via the keylog")
		// Agent-side mirrors of the record command's upstream-TLS flags.
		// The agent is the process that actually dials the upstream, and
		// on containerised runs it cannot read the host's keploy.yml, so
		// argv is the only propagation channel. The CA path is resolved
		// here, inside the agent's filesystem.
		cmd.Flags().Bool("upstream-tls-verify", c.cfg.Agent.UpstreamTLSVerify, "Verify the real upstream server's TLS certificate on the agent's own outbound dials")
		cmd.Flags().String("upstream-tls-ca-cert", c.cfg.Agent.UpstreamTLSCACert, "PEM file of extra trust anchors for --upstream-tls-verify, resolved on the agent's filesystem")
		// Internal orchestrator→agent propagation flag. The user-
		// facing surface for the channel-binding shim lives in the
		// enterprise CLI provider; this flag exists on `keploy agent`
		// so the agent subprocess can parse the argv the orchestrator
		// forwards. OSS builds have no cbshim factory registered, so
		// the value flows through but produces a no-op at proxy.New.
		cmd.Flags().Bool("channel-binding-shim", c.cfg.Agent.ChannelBindingShim, "Internal: agent-side mirror of the channel-binding shim flag. Set by the orchestrator subprocess spawn; not intended to be set by users directly.")
		_ = cmd.Flags().MarkHidden("channel-binding-shim")
		// Internal orchestrator→agent flag: mock mode skips ingress/bind port
		// relocation (the wrapped process is a test runner, not a server).
		cmd.Flags().Bool("mock-mode", c.cfg.Agent.MockMode, "Internal: agent-side mirror of `keploy mock` mode; disables ingress port relocation. Set by the orchestrator, not by users.")
		_ = cmd.Flags().MarkHidden("mock-mode")
		cmd.Flags().Bool("record-requests", c.cfg.Agent.RecordRequests, "Internal: keeps the ingress hooks on in mock mode. Set by the orchestrator, not by users.")
		_ = cmd.Flags().MarkHidden("record-requests")
		// Internal orchestrator→agent flag: a run that learns noise settles
		// each test's calls before its misses are read (SetupOptions.SettleReads).
		cmd.Flags().Bool("settle-reads", c.cfg.Agent.SettleReads, "Internal: settle a test's calls before a replay reads its misses. Set by the orchestrator, not by users.")
		_ = cmd.Flags().MarkHidden("settle-reads")
		// Internal orchestrator→agent flag: the proven model's staging switch.
		// The CLI reads KEPLOY_PROVEN, but the agent does not inherit it (sudo
		// drops the environment, the agent container is not given it), so the
		// launchers pass it as this flag (provenswitch.AgentArgs), and the agent
		// pins its switch from it, on or off. It is read with
		// cmd.Flags().GetBool only: viper's KEPLOY_ env mapping would make
		// viper.GetBool("proven") answer from the agent's own KEPLOY_PROVEN,
		// which must never decide an agent's switch.
		cmd.Flags().Bool(provenswitch.AgentFlag, false, "Internal: the proven model's staging switch (KEPLOY_PROVEN=1), passed by the keploy client that starts this agent. Not intended to be set by users directly.")
		_ = cmd.Flags().MarkHidden(provenswitch.AgentFlag)
		// Internal orchestrator→agent flag: the exact view's verify mode
		// (KEPLOY_EXACT_VIEW_VERIFY=1 on the client, CI's lanes under the
		// proven switch), which the agent does not inherit either.
		cmd.Flags().Bool(provenswitch.VerifyFlag, false, "Internal: recompute each read of the exact view and fail on any difference (KEPLOY_EXACT_VIEW_VERIFY=1), passed by the keploy client that starts this agent. Not intended to be set by users directly.")
		_ = cmd.Flags().MarkHidden(provenswitch.VerifyFlag)
		// Internal orchestrator->agent flag: forwards an explicit
		// KEPLOY_INTERNAL setting across sudo (telemetry.AgentArgs) so the
		// native agent emits the same raw keploy_internal_env fact.
		cmd.Flags().Bool(telemetry.AgentFlag, false, "Internal: forwards explicit KEPLOY_INTERNAL from the keploy client that starts this agent. Not intended to be set by users directly.")
		_ = cmd.Flags().MarkHidden(telemetry.AgentFlag)
		// Internal orchestrator→agent flag: the Docker endpoint the client
		// uses (its DOCKER_HOST), which sudo drops, for naming container
		// destinations (containerkey.AgentArgs). Passed only under the proven
		// switch; without it the agent asks the environment's endpoint.
		cmd.Flags().String(containerkey.AgentFlag, "", "Internal: the Docker endpoint of the keploy client that starts this agent, for naming container destinations. Not intended to be set by users directly.")
		_ = cmd.Flags().MarkHidden(containerkey.AgentFlag)
		cmd.Flags().Uint64P("build-delay", "b", c.cfg.Agent.BuildDelay, "User provided time to wait docker container build")
		cmd.Flags().UintSlice("pass-through-ports", c.cfg.Agent.PassThroughPorts, "Ports to bypass the proxy server and ignore the traffic")
		// --ca-java-home is the manual override for the app-aware Java
		// truststore install. When the auto-detector in
		// pkg/agent/proxy/tls/java_detect.go cannot resolve the app's JDK
		// (exotic launcher, containerised re-exec), operators can point
		// at the correct JDK with --ca-java-home=/path/to/jdk. Empty
		// string = auto-detect from /proc/<client-pid>/{environ,exe}.
		cmd.Flags().String("ca-java-home", c.cfg.Agent.CAJavaHome, "Override JAVA_HOME for Keploy CA truststore install (auto-detected from /proc/<client-pid> by default)")
		// Mirror the orchestrator-side --max-memory-per-conn / --queue-size
		// flags on the agent command so containerised agents
		// (docker-compose, k8s sidecar) honour values forwarded via argv
		// — the host's keploy.yml is not bind-mounted into the agent
		// container, so argv is the only propagation channel here.
		// Hidden: only relevant when the operator already knows they
		// need to bump these (saw drops with reason per_conn_cap).
		// See pkg/agent/proxy/relay/config.go.
		cmd.Flags().Uint64("max-memory-per-conn", c.cfg.Record.RecordBuffer.MaxMemoryPerConnection, "Bytes; per-connection recording buffer cap (default 64MiB).")
		cmd.Flags().Int("queue-size", c.cfg.Record.RecordBuffer.QueueSize, "Number of chunk slots in the recorder-to-parser hand-off channel (default 1024).")
		cmd.Flags().Duration("consumer-stall-grace", c.cfg.Record.RecordBuffer.ConsumerStallGrace, "How long a closing connection waits on a parser that has stopped draining before abandoning its queued chunks (default 2s).")
		cmd.Flags().Duration("half-close-grace", c.cfg.Record.RecordBuffer.HalfCloseGrace, "How long a half-closed connection keeps copying the other direction while it is IDLE, before giving up (default 10s). Every forwarded chunk re-arms it, so a peer that is still answering is never cut off. Negative disables half-close and restores tearing both directions down on the first EOF.")
		_ = cmd.Flags().MarkHidden("max-memory-per-conn")
		_ = cmd.Flags().MarkHidden("queue-size")
		_ = cmd.Flags().MarkHidden("consumer-stall-grace")
		_ = cmd.Flags().MarkHidden("half-close-grace")

	default:
		return errors.New("unknown command name")
	}

	return nil
}

func (c *CmdConfigurator) AddUncommonFlags(cmd *cobra.Command) {
	switch cmd.Name() {
	case "record":
		cmd.Flags().Duration("record-timer", 0, "User provided time to record its application (e.g., \"5s\" for 5 seconds, \"1m\" for 1 minute)")
		cmd.Flags().String("base-path", c.cfg.Record.BasePath, "Base URL to hit the server while recording the testcases")
		cmd.Flags().Bool("ignore-static-assets", c.cfg.Record.IgnoreStaticAssets, "Skip recording successful GET/HEAD web static asset responses (CSS, JS, fonts, images, audio, video) as test cases")
		cmd.Flags().Int("enable-sampling", c.cfg.Record.EnableSampling, "Enable sampling of testcases")
		cmd.Flags().Lookup("enable-sampling").NoOptDefVal = "5"
		cmd.Flags().Uint64("memory-limit", c.cfg.Record.MemoryLimit, "Memory limit for the keploy-agent container in MB")
		cmd.Flags().String("metadata", c.cfg.Record.Metadata, "Metadata to be stored in config.yaml as key-value pairs (e.g., \"key1=value1,key2=value2\")")
		cmd.Flags().String("tls-private-key-path", c.cfg.Record.TLSPrivateKeyPath, "Path to the private key for TLS connection")
		// Upstream (destination-side) TLS verification. Off by default:
		// keploy must never be stricter than the app it records — an app
		// on sslmode=require / tls=skip-verify chose not to authenticate
		// its upstream, and a dest-side handshake failure falls through
		// to raw passthrough, which drops the mock silently. Not a
		// CA-bundle limitation; crypto/tls uses the system pool for free.
		cmd.Flags().Bool("upstream-tls-verify", c.cfg.Record.UpstreamTLS.Verify, "Verify the real upstream server's TLS certificate on keploy's own outbound dials during record. Off by default so keploy is never stricter than the application it records.")
		cmd.Flags().String("upstream-tls-ca-cert", c.cfg.Record.UpstreamTLS.CACert, "PEM file of extra trust anchors for --upstream-tls-verify, appended to the system pool. Resolved on the agent's filesystem, which for docker/k8s runs is not the host's.")
		cmd.Flags().Bool("capture-packets", c.cfg.Record.CapturePackets, "Capture raw network packets on the proxy ports and write a pcap file into each test-set directory")
		cmd.Flags().Bool("opportunistic-tls-intercept", c.cfg.Record.OpportunisticTLSIntercept, "Sniff and hijack TLS connections in passthrough mode. Bytes flow verbatim between app and upstream until a TLS ClientHello is seen; the proxy then MITM-terminates both halves so the captured pcap is decryptable. Independent of --global-passthrough.")
		// Advanced record-buffer tuning. Hidden from --help: only relevant
		// when the operator already knows they need to bump these (saw
		// per_conn_cap drops in agent logs). Env vars
		// KEPLOY_RECORD_MAX_MEMORY_PER_CONN and KEPLOY_RECORD_QUEUE_SIZE
		// override these flags.
		cmd.Flags().Uint64("max-memory-per-conn", c.cfg.Record.RecordBuffer.MaxMemoryPerConnection, "Bytes; per-connection recording buffer cap (default 64MiB). Bump if you see per_conn_cap drops.")
		cmd.Flags().Int("queue-size", c.cfg.Record.RecordBuffer.QueueSize, "Number of chunk slots in the recorder-to-parser hand-off channel (default 1024). Does not bound recording; raise max-memory-per-conn for per_conn_cap drops.")
		cmd.Flags().Duration("consumer-stall-grace", c.cfg.Record.RecordBuffer.ConsumerStallGrace, "How long a closing connection waits on a parser that has stopped draining before abandoning its queued chunks (default 2s). Bounds stalled time, not elapsed time, and is only consulted after close.")
		cmd.Flags().Duration("half-close-grace", c.cfg.Record.RecordBuffer.HalfCloseGrace, "How long a half-closed connection keeps copying the other direction while it is IDLE, before giving up (default 10s). Every forwarded chunk re-arms it, so a peer that is still answering is never cut off. Negative disables half-close and restores tearing both directions down on the first EOF.")
		_ = cmd.Flags().MarkHidden("max-memory-per-conn")
		_ = cmd.Flags().MarkHidden("queue-size")
		_ = cmd.Flags().MarkHidden("consumer-stall-grace")
	case "test":
		cmd.Flags().StringSliceP("test-sets", "t", utils.Keys(c.cfg.Test.SelectedTests), "Testsets to run e.g. --testsets \"test-set-1, test-set-2\"")
		cmd.Flags().String("host", c.cfg.Test.Host, "Custom host to replace the actual host in the testcases")
		cmd.Flags().Uint32("port", c.cfg.Test.Port, "Custom http port to replace the actual port in the testcases")
		cmd.Flags().Uint32("grpc-port", c.cfg.Test.GRPCPort, "Custom grpc port to replace the actual port in the testcases")
		cmd.Flags().Uint32("sse-port", c.cfg.Test.SSEPort, "Custom SSE port to replace the actual port in the SSE testcases")
		cmd.Flags().Uint64P("delay", "d", 5, "User provided time to run its application")
		cmd.Flags().String("health-url", c.cfg.Test.HealthURL, "HTTP(S) URL polled before the first test is fired; the first 2xx response proceeds immediately. If it gives no 2xx within --health-poll-timeout, the first test waits instead for the app to accept a connection on its port. Empty (default): the first test waits --delay, then for the app to accept a connection on its port.")
		cmd.Flags().String("health-path", c.cfg.Test.HealthPath, "Request path polled on the address the recorded tests actually dial, before the first test is fired — e.g. /health. Needs no host or port, so it works when the published port is assigned at runtime. Any completed HTTP response counts as ready. Ignored when --health-url is set (that takes precedence). Empty (default) uses a keploy-reserved probe path.")
		cmd.Flags().String("health-scheme", c.cfg.Test.HealthScheme, "Override the scheme for --health-path probing (http or https). Empty (default) uses the scheme the recorded tests dial. Ignored when --health-url is set.")
		cmd.Flags().Bool("disable-app-ready-probe", c.cfg.Test.DisableAppReadyProbe, "Turn off every address-based readiness probe before the first test (the docker/compose published-port gates, --app-ready-probe-addr, and the recorded-target fallback), plus the reset-resend readiness re-gate. Use when a connect-then-close probe is destructive in your environment — notably an app reached through `kubectl port-forward`, where probing can tear the forward down. With no --health-url, replay waits the fixed --delay and then fires the first test. A --health-url is still polled; when it has not answered 2xx within --health-poll-timeout and keploy runs the app itself, replay keeps polling it until it does, the app exits, or keploy is stopped, saying every 30 s that it still waits (for an app keploy does not run, it falls back to the fixed --delay). A test request the app refuses is sent again every 250 ms while keploy runs the app, with no probe of its address in between.")
		cmd.Flags().Duration("health-poll-timeout", c.cfg.Test.HealthPollTimeout, "How long keploy waits for an HTTP answer before the first test (--health-url's 2xx, or any answer on the app's port, a docker or compose published port included, counted from its TCP accept) before it settles for that accept, warns and fires (e.g. 60s, 3m). The wait for that accept has no time limit: it ends when the app accepts, when the app exits (the test set then fails), or when keploy is stopped. A ready app pays nothing.")
		cmd.Flags().String("proto-file", c.cfg.Test.ProtoFile, "Path of main proto file")
		cmd.Flags().String("proto-dir", c.cfg.Test.ProtoDir, "Path of the directory where all protos of a service are located")
		cmd.Flags().StringArray("proto-include", c.cfg.Test.ProtoInclude, "Path of directories to be included while parsing import statements in proto files")
		cmd.Flags().Uint64("api-timeout", c.cfg.Test.APITimeout, "User provided timeout for calling its application")
		// Default mirrors keploy.yml's `disableMapping` (zero-value false → mapping
		// enabled). Hardcoding the default to true silently disabled mapping-based
		// mock filtering in test mode even when mappings.yaml was correctly
		// produced during record, forcing replay onto the brittle timestamp-window
		// path that loses tightly-spaced per-test mocks (listmonk-postgres
		// pipeline 604, 3/38 tests with ~117 µs boundary races on the
		// session-lookup query). determineMockingStrategy already falls back to
		// timestamp-based filtering when no mappings.yaml exists, so flipping
		// the default does not break recordings without mapping data.
		cmd.Flags().Bool("disable-mapping", c.cfg.DisableMapping, "Disable mapping of testcases during test mode")
		cmd.Flags().Bool("retry-passing-test", c.cfg.RetryPassing, "Enable retry passing test mode")
		cmd.Flags().Bool("disableAutoHeaderNoise", c.cfg.Test.DisableAutoHeaderNoise, "Disable automatic noise for flaky headers: signing/tracing headers during mock matching, and per-request response headers (Date, X-Request-Id, trace ids) during response assertion")
		cmd.Flags().String("mongo-password", c.cfg.Test.MongoPassword, "Authentication password for mocking MongoDB conn")
		cmd.Flags().String("coverage-report-path", c.cfg.Test.CoverageReportPath, "Write a go coverage profile to the file in the given directory.")
		cmd.Flags().VarP(&c.cfg.Test.Language, "language", "l", "Application programming language")
		cmd.Flags().Bool("ignore-ordering", c.cfg.Test.IgnoreOrdering, "Ignore ordering of array in response")
		cmd.Flags().Bool("skip-coverage", c.cfg.Test.SkipCoverage, "skip code coverage computation while running the test cases")
		cmd.Flags().Bool("remove-unused-mocks", c.cfg.Test.RemoveUnusedMocks, "Clear the unused mocks for the passed test-sets")
		cmd.Flags().Bool("fallBack-on-miss", c.cfg.Test.FallBackOnMiss, "[DEPRECATED] This flag is ignored. Replay is now always deterministic.")
		_ = cmd.Flags().MarkDeprecated("fallBack-on-miss", "replay is now always deterministic; this flag is ignored")
		cmd.Flags().String("jacoco-agent-path", c.cfg.Test.JacocoAgentPath, "Only applicable for test coverage for Java projects. You can override the jacoco agent jar by proving its path")
		cmd.Flags().String("base-path", c.cfg.Test.BasePath, "Custom api basePath/origin to replace the actual basePath/origin in the testcases; App flag is ignored and app will not be started & instrumented when this is set since the application running on a different machine. Write it as an http or https URL with a host (http://staging:8080/api) or as a path prefix (/api). Its host and port are where the HTTP tests are sent, under that host's name (test.host is not used, a test.port still replaces the port); gRPC tests go to that host on the port they were recorded on (or test.grpcPort). For gRPC tests recorded over TLS whose app answers without TLS, name the gRPC app's own host and port (http://H:<gRPC port>) and pass --port for the HTTP tests. No outgoing call is mocked")
		cmd.Flags().Bool("update-template", c.cfg.Test.UpdateTemplate, "[DEPRECATED] This flag is ignored. config.yaml keeps the recorded template values; {{capture ...}} placeholders take each run's values as it goes.")
		_ = cmd.Flags().MarkDeprecated("update-template", "keploy test no longer writes a run's template values into config.yaml; this flag is ignored")
		cmd.Flags().Bool("mocking", true, "enable/disable mocking for the testcases")
		cmd.Flags().StringSlice("allow-egress", c.cfg.Test.AllowEgress, "What the replay may reach on the real network (repeat or comma-separated). \"dns\" forwards a DNS query no mock answers to the host's and public resolvers too; without it a miss is forwarded only to a resolver inside the replay's own network (docker's, the container network's or the cluster's)")
		cmd.Flags().Bool("disable-line-coverage", c.cfg.Test.DisableLineCoverage, "Disable line coverage generation.")
		cmd.Flags().Bool("must-pass", c.cfg.Test.MustPass, "enforces that the tests must pass, if it doesn't, remove failing testcases")
		cmd.Flags().Uint32Var(&c.cfg.Test.MaxFailAttempts, "max-fail-attempts", 5, "maximum number of testset failure that can be allowed during must-pass mode")
		cmd.Flags().Uint32Var(&c.cfg.Test.MaxFlakyChecks, "flaky-check-retry", 1, "maximum number of retries to check for flakiness")
		cmd.Flags().Bool("compare-all", false, "Compare all response body types including non-JSON (default: false: a non-JSON body is compared only when it differs in kind from the recorded one - JSON against non-JSON, or empty against non-empty - or under KEPLOY_PROVEN=1, which compares every body)")
		cmd.Flags().Bool("schema-match", false, "Compare only the schema of the response body")
		cmd.Flags().Bool("mock-noise-detection", c.cfg.Test.MockNoiseDetection, "Detect request-body fields that drift between recording and replay and persist them as field-path noise (req_body_noise) during auto-replay matching. Available to any parser that implements the shared mock-noise adapter")
		cmd.Flags().Bool("mock-noise-strict", c.cfg.Test.MockNoiseStrict, "Strictly enforce learned request-body noise during mock matching: a candidate mock carrying req_body_noise is rejected when any field OUTSIDE its learned/user-configured noise drifted. Available to any parser that implements the shared mock-noise adapter")
		cmd.Flags().Bool("schema-noise-detection", c.cfg.Test.SchemaNoiseDetection, "Detect request-body fields that drift between recording and replay and persist them as field-path noise (req_body_noise) during auto-replay matching. Available to any parser that implements the shared schema-noise adapter")
		cmd.Flags().Bool("schema-noise-strict", c.cfg.Test.SchemaNoiseStrict, "Strictly enforce learned request-body noise during mock matching: a candidate mock carrying req_body_noise is rejected when any field OUTSIDE its learned/user-configured noise drifted. Available to any parser that implements the shared schema-noise adapter. Same behaviour the in-cluster replay path enforces; previously configurable only via keploy.yml")
		cmd.Flags().Bool("strict-failure", c.cfg.Test.StrictFailure, "Mark response-failing tests as FAILED even if the consumed mock set also diverged from the recorded mapping. By default such a test is demoted to OBSOLETE and reported not judged: keploy cannot tell a regression from a stale mapping, so the test set is not judged and keploy exits non-zero; re-record, or run with --disable-mapping --update-test-mapping. The per-test mappingDiff block is still written for diagnostics.")
		// Default false is deliberate: a response-matched test whose
		// expected mock went unconsumed passes today, so defaulting this true
		// would flip existing suites red on upgrade. With it off, a
		// response-failing one is demoted to OBSOLETE and reported not judged;
		// with it on, that test is FAILED instead. See
		// keploy-consumer-design-v2.md §5 (false-pass row 0) and §7 slice 4.
		cmd.Flags().Bool("assert-dependencies", c.cfg.Test.AssertDependencies, "Fail a test whose recorded per-test dependency was NOT observed during that test's window (an expected, mapped, non-reusable-tier mock went unconsumed): FAILED status, failed test set, non-zero exit. Default false — such a test still passes when its response matched (a response-failing one is demoted to OBSOLETE and reported not judged). Unlike --strict-failure (which promotes only tests whose RESPONSE also failed) this catches the response-matched-but-dependency-vanished case. ELIGIBILITY: only per-test-tier mocks are asserted; untagged HTTP/Postgres/MySQL egress is session-tier and is excluded, so for such a recording nothing is eligible and every test reports dependencies_checked=false (NOT CHECKED, not clean). keploy logs one warning per test set naming the reason whenever the assertion cannot run. Full contract: the assertDependencies doc in config.")
		cmd.Flags().Bool("update-test-mapping", c.cfg.Test.UpdateTestMapping, "Update the mapping of the test cases that pass from what they consumed (a test case that does not pass keeps its recorded mapping)")
		// Start the user app ONCE for the whole replay run instead of
		// restarting it per test-set. Required to surface cross-test-set
		// bugs that need a long-lived TCP connection (asyncpg, JDBC pool,
		// etc.) to manifest — without it every test-set gets a fresh app
		// process and fresh connections, so parser-side cohort-staleness
		// bugs (see keploy/integrations#203) cannot trigger. When the
		// flag is set, --delay is honoured only on the FIRST test-set;
		// subsequent test-sets skip the delay because the app is already
		// warm. Works for every cmdType that has a user application to
		// manage (docker-compose, docker-run, docker-start, native).
		cmd.Flags().Bool("keep-app-alive", c.cfg.Test.KeepAppAlive, "Start the user application ONCE for the whole replay run and reuse it across all test-sets (instead of restarting per test-set). --delay applies only to the first test-set. Works with all cmdTypes (docker-compose, docker-run, docker-start, native).")
	}
}

func aliasNormalizeFunc(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	var flagNameMapping = map[string]string{
		"testsets":                  "test-sets",
		"fullBody":                  "full",
		"reportPath":                "report-path",
		"tc":                        "test-case",
		"delay":                     "delay",
		"apiTimeout":                "api-timeout",
		"mongoPassword":             "mongo-password",
		"tlsPrivateKeyPath":         "tls-private-key-path",
		"coverageReportPath":        "coverage-report-path",
		"language":                  "language",
		"ignoreOrdering":            "ignore-ordering",
		"coverage":                  "coverage",
		"removeUnusedMocks":         "remove-unused-mocks",
		"goCoverage":                "go-coverage",
		"fallBackOnMiss":            "fallBack-on-miss",
		"basePath":                  "base-path",
		"ignoreStaticAssets":        "ignore-static-assets",
		"updateTemplate":            "update-template",
		"mocking":                   "mocking",
		"configPath":                "config-path",
		"path":                      "path",
		"port":                      "port",
		"grpcPort":                  "grpc-port",
		"ssePort":                   "sse-port",
		"proxyPort":                 "proxy-port",
		"incomingProxyPort":         "incoming-proxy-port",
		"dnsPort":                   "dns-port",
		"command":                   "command",
		"cmdType":                   "cmd-type",
		"buildDelay":                "build-delay",
		"containerName":             "container-name",
		"fromContainer":             "from-container",
		"networkName":               "network-name",
		"passThroughPorts":          "pass-through-ports",
		"disableHandshakeHold":      "disable-handshake-hold",
		"memoryLimit":               "memory-limit",
		"maxMemoryPerConnection":    "max-memory-per-conn",
		"queueSize":                 "queue-size",
		"consumerStallGrace":        "consumer-stall-grace",
		"halfCloseGrace":            "half-close-grace",
		"appId":                     "app-id",
		"appName":                   "app-name",
		"generateGithubActions":     "generate-github-actions",
		"disableTele":               "disable-tele",
		"disableANSI":               "disable-ansi",
		"jsonOutput":                "json",
		"selectedTests":             "selected-tests",
		"testReport":                "test-report",
		"enableTesting":             "enable-testing",
		"inDocker":                  "in-docker",
		"keployContainer":           "keploy-container",
		"keployNetwork":             "keploy-network",
		"recordTimer":               "record-timer",
		"healthUrl":                 "health-url",
		"healthPath":                "health-path",
		"healthScheme":              "health-scheme",
		"healthPollTimeout":         "health-poll-timeout",
		"disableAppReadyProbe":      "disable-app-ready-probe",
		"urlMethods":                "url-methods",
		"inCi":                      "in-ci",
		"protoFile":                 "proto-file",
		"protoDir":                  "proto-dir",
		"protoInclude":              "proto-include",
		"allowHighRisk":             "allow-high-risk",
		"disableMapping":            "disable-mapping",
		"compareAll":                "compare-all",
		"schemaMatch":               "schema-match",
		"mockNoiseDetection":        "mock-noise-detection",
		"mockNoiseStrict":           "mock-noise-strict",
		"schemaNoiseDetection":      "schema-noise-detection",
		"schemaNoiseStrict":         "schema-noise-strict",
		"updateTestMapping":         "update-test-mapping",
		"capturePackets":            "capture-packets",
		"opportunisticTlsIntercept": "opportunistic-tls-intercept",
		// record.upstreamTls is a nested block, so the keploy.yml key is
		// dotted where the sibling entries above are single-segment. The
		// alias is what lets a lookup by config key resolve to the flag.
		"upstreamTls.verify": "upstream-tls-verify",
		"upstreamTls.caCert": "upstream-tls-ca-cert",
		"keepAppAlive":       "keep-app-alive",
	}

	if newName, ok := flagNameMapping[name]; ok {
		name = newName
	}
	return pflag.NormalizedName(name)
}

// Validate is what every command checks in its PreRunE, before it runs: this
// machine (isCompatible), keploy.yml and the flags (PreProcessFlags), then the
// flags' values (ValidateFlags). Each refusal is said in keploy's log where it
// is found, and no usage text follows it. cobra has parsed the command line by
// then, and a line it could not parse never gets here: main says that error in
// one line, with where the command's help is. A refusal is about the values
// (--must-pass with no --test-sets), keploy.yml, or this machine, and its log
// line says which. AddFlags silences cobra's own error line, but cobra still
// printed the command's usage text under an error from PreRunE: 75 lines for
// test, which said nothing about the refusal and scrolled the line that did
// out of view. A command Validate lets through is left as it was.
func (c *CmdConfigurator) Validate(ctx context.Context, cmd *cobra.Command) error {
	err := c.validate(ctx, cmd)
	if err != nil {
		cmd.SilenceUsage = true
	}
	return err
}

func (c *CmdConfigurator) validate(ctx context.Context, cmd *cobra.Command) error {
	// Doctor diagnoses the host, so the recording startup gate must
	// not run before it: on a kernel too old for eBPF, `keploy
	// doctor` is exactly the command that has to explain why. Its
	// kernel check reports the incompatibility in the result
	// instead of this gate rejecting the diagnostic outright.
	if cmd.Name() != "doctor" {
		if err := isCompatible(c.logger); err != nil {
			return err
		}
	}
	defaultCfg := *c.cfg
	err := c.PreProcessFlags(cmd)
	if err != nil {
		c.logger.Error("failed to preprocess flags", zap.Error(err))
		return err
	}
	err = c.ValidateFlags(ctx, cmd)
	if errors.Is(err, errNoCommand) {
		// Said once, with a line of the user's own command to copy that
		// starts an application the way keploy runs here, and not again as
		// "failed to validate flags".
		utils.LogError(c.logger, nil, errNoCommand.Error())
		example := NativeExample(cmd.Name())
		if c.cfg.InDocker {
			example = DockerExample(cmd.Name())
		}
		c.logger.Info(LogExample(example))
		return err
	}
	if errors.Is(err, ErrNoTestSets) {
		// Said by ValidateFlags, with the command that records test-sets,
		// and not again as "failed to validate flags".
		return err
	}
	if err != nil {
		c.logger.Error("failed to validate flags", zap.Error(err))
		return err
	}

	// Only a run that records or tests keploy.yml's app writes the name into
	// it; every other command, the agent and mock record among them, reads it.
	appName, err := AppName(c.logger, c.cfg.AppName, ConfigFile, RecordsOrTests(cmd))
	if err != nil {
		// Said here, as every other refusal is: nothing else says it.
		utils.LogError(c.logger, err, "failed to get the last directory for appName")
		return fmt.Errorf("failed to get the last directory for appName: %v", err)
	}
	c.cfg.AppName = appName

	// The "create config file if missing" behavior is meaningful
	// only for user-facing commands (record/test/etc.) that are
	// expected to persist keploy.yml for reuse across invocations.
	// The `agent` subcommand is a worker process spawned by the
	// parent keploy: it still reads an existing keploy.yml via
	// loader.Read in PreProcessFlags to pick up the same
	// settings the parent resolved, but it has no use for writing
	// a fresh one if the file is missing — the parent has already
	// handed it the effective config via CLI flags + env. Running
	// CreateConfigFile from the agent therefore produces a file
	// no one reads; worse, on containerised runs the host's
	// absolute --config-path doesn't resolve inside the agent's
	// filesystem and the call fails with a misleading ENOENT
	// "failed to write config file" ERROR (kafka-ecommerce CI
	// run 2541/10). Skip the create-on-missing branch for the
	// agent subcommand specifically. `doctor` is skipped for the
	// same shape of reason: it is a read-only host diagnostic whose
	// contract is to change nothing — creating keploy.yml would
	// break it, and on a read-only directory the write failure
	// would stop the probes from running at all.
	if !IsConfigFileFound && cmd.Name() != "agent" && cmd.Name() != "doctor" {
		err := c.CreateConfigFile(ctx, defaultCfg)
		if err != nil {
			c.logger.Error("failed to create config file", zap.Error(err))
			return err
		}
	}
	return nil
}

// AppName is the name a run records and reports under. configured, the
// name the run was given (--app-name, KEPLOY_APPNAME, or appName in
// keploy.yml or its override), is kept unless it is blank: a name of spaces
// alone, like the "" a YAML null (appName:, ~, null, Null) reads as, names no
// app, as enterprise reads keploy.yml. PreProcessFlags drops a blank
// --app-name or KEPLOY_APPNAME before it reads keploy.yml (dropBlankAppName),
// and a blank appName in the override file as it merges that file, so
// keploy.yml's appName is not hidden by one. A run given none is named:
//   - with no keploy.yml (configFile ""), after its git repository and its
//     folder's path inside it, or after its folder outside one
//     (utils.DefaultAppName); the keploy.yml the run writes keeps the name;
//   - with a keploy.yml that names no app, an existing project's, after its
//     folder, as every run named it before keploy read repositories, so the
//     project keeps its name. With write, a run from the keploy.yml's own
//     folder writes the name into it once (tools.AddAppName), for later runs
//     to read, its line ending with config.KeptAppNameNote, which says
//     keploy, not the user, chose it; a file it cannot write is said in a
//     warning, and the run goes on under that name.
//
// It fails, as utils.WorkingDirectory does, once the working directory is
// gone, whatever the run was given.
func AppName(logger *zap.Logger, configured, configFile string, write bool) (string, error) {
	dir, err := utils.WorkingDirectory()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(configured) != "" {
		return configured, nil
	}
	if configFile == "" {
		name, from := utils.AppNameFor(dir)
		logger.Info(fmt.Sprintf("Naming the app %q after %s; set appName in keploy.yml or pass --app-name to name it otherwise", name, from))
		return name, nil
	}
	old := filepath.Base(dir)
	// A keploy.yml in another folder (--config-path) may be shared by the
	// services of a monorepo, each run named after its own folder: a name
	// written into it would rename the others, so only a run from the
	// file's own folder writes one.
	if !write || !sameFolder(filepath.Dir(configFile), dir) {
		return old, nil
	}
	if err := tools.AddAppName(configFile, old); err != nil {
		logger.Warn(fmt.Sprintf("%s names no app, so this run uses %q, the name runs from this folder have had; keploy could not write it into the file (%v): set appName there to keep it", configFile, old, err))
		return old, nil
	}
	logger.Info(fmt.Sprintf("%s named no app, so keploy wrote appName %q into it: the name runs from this folder have had, which the project keeps", configFile, old))
	return old, nil
}

// RecordsOrTests says whether cmd records or tests the app keploy.yml names:
// keploy record and keploy test, and enterprise's record sandbox and test
// sandbox, which record and test through them. Only these write the app's
// name into a keploy.yml that names none. Every other command reads the name
// and leaves the file as it is: the agent, report, an enterprise app, branch,
// mock registry or cloud command, and keploy mock record and mock replay,
// whose app is not keploy.yml's appName but --app's, or the one enterprise
// looks up for the folder (so a name they wrote would be another app's than
// the one they use). cmd is named by its path below the root command, so
// contract test is not test; a command with no parent is taken by its own
// name.
func RecordsOrTests(cmd *cobra.Command) bool {
	path := cmd.Name()
	for c := cmd.Parent(); c != nil && c.HasParent(); c = c.Parent() {
		path = c.Name() + " " + path
	}
	switch path {
	case "record", "test", "record sandbox", "test sandbox":
		return true
	}
	return false
}

// sameFolder says whether a and b are one folder, by whatever paths.
func sameFolder(a, b string) bool {
	// A folder Stat fails for is nil, which is the same file as none.
	fa, _ := os.Stat(a)
	fb, _ := os.Stat(b)
	return os.SameFile(fa, fb)
}

func (c *CmdConfigurator) PreProcessFlags(cmd *cobra.Command) error {
	// 0) A blank --app-name or KEPLOY_APPNAME names no app, so it is no
	// choice: dropped before viper reads the layers below.
	dropBlankAppName(c.logger, cmd.Flags())

	// 1) Bind flags (highest precedence in Viper)
	// used to bind common flags for commands like record, test. For eg: PATH, PORT, COMMAND etc.
	if err := viper.BindPFlags(cmd.Flags()); err != nil {
		errMsg := "failed to bind flags to config"
		utils.LogError(c.logger, err, errMsg)
		return errors.New(errMsg)
	}

	// 2) Env: KEPLOY_*
	viper.AutomaticEnv()
	viper.SetEnvPrefix("KEPLOY")

	// 3) Nested flag binding (your existing util)
	if err := utils.BindFlagsToViper(c.logger, cmd, mockViperPrefix(cmd)); err != nil {
		errMsg := "failed to bind cmd specific flags to viper"
		utils.LogError(c.logger, err, errMsg)
		return errors.New(errMsg)
	}

	if f := cmd.Flags().Lookup("test-run"); cmd.Name() == "normalize" && f != nil {
		if err := viper.BindPFlag("normalize.testReport", f); err != nil {
			return err
		}
	}

	// 4) Use provided configPath and convert to absolute path
	configPath, err := cmd.Flags().GetString("config-path")
	if err != nil {
		utils.LogError(c.logger, nil, "failed to read the config path")
		return err
	}

	// Convert to absolute path to ensure viper can find the config file correctly
	absConfigPath, err := utils.GetAbsPath(configPath)
	if err != nil {
		errMsg := fmt.Sprintf("failed to convert config path to absolute path: %v", err)
		utils.LogError(c.logger, err, errMsg)
		return errors.New(errMsg)
	}
	configPath = absConfigPath

	c.logger.Debug("config path is ", zap.String("configPath", configPath))

	// 5) Read the base config: keploy.yaml or keploy.yml in configPath, and
	// nothing else. viper's own lookup -- SetConfigName("keploy") with a
	// config type set -- also took keploy.json/.toml/.env/.ini/... and a file
	// named just `keploy`, all parsed as YAML. `keploy` is the binary itself
	// when it is downloaded into the project, so a command run beside it
	// stopped with "failed to read config file" (the YAML parser rejecting the
	// binary: "invalid trailing UTF-8 octet" on macOS, "control characters are
	// not allowed" on Linux) until a keploy.yml existed. Under the default
	// --path, <path>/keploy is also where keploy keeps its tests, which
	// utils.EnsureKeployPathIsFolder explains.
	configFile := loader.Find(configPath)
	ConfigFile = configFile
	viper.SetConfigType("yml")
	// files keeps test.globalNoise as keploy.yml and the override write it,
	// for the Unmarshal below: viper lowercases its keys and splits them on
	// ".", and they are url regexes and field paths (loader.Files).
	files := loader.New(viper.GetViper())
	if configFile == "" {
		IsConfigFileFound = false
		c.logger.Debug("config file not found; proceeding with flags only")
	} else {
		// keploy.yml is a file of the repository keploy runs in, which a cloned
		// repo decides: files.Read is viper's read of it, bounded -- a FIFO,
		// a link to /dev/zero or a file past keploy's limits is refused, where
		// viper.ReadInConfig blocked for good or ran out of memory.
		readFailed := false
		if err := files.Read(configFile); err != nil {
			if cmd.Name() == "doctor" {
				// Doctor diagnoses the host, not the app config: a
				// malformed keploy.yml must not stop the probes.
				// Continue flags-only (the override merge below is
				// skipped with the base read) and say so.
				c.logger.Warn("doctor: ignoring unreadable config file and continuing with defaults",
					zap.String("file", configFile), zap.Error(err))
				readFailed = true
				IsConfigFileFound = false
			} else {
				errMsg := "failed to read config file"
				utils.LogError(c.logger, err, errMsg, zap.String("file", configFile))
				return errors.New(errMsg)
			}
		}
		if !readFailed {
			// 6) Base exists → try merging <last-dir>.keploy.yml (override) from the application folder (current working directory)
			lastDir, err := utils.GetLastDirectory()
			if err != nil {
				errMsg := "failed to get last directory name for override config file"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			// Get current working directory (application folder) for override file
			appDir, err := os.Getwd()
			if err != nil {
				errMsg := "failed to get current working directory for override config file"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			// overridePath is <appDir>/<lastDir>.keploy.yml (in application folder, not configPath)
			overridePath := filepath.Join(appDir, fmt.Sprintf("%s.keploy.yml", lastDir))

			if _, statErr := os.Stat(overridePath); statErr == nil {
				// The name the run has before the override: keploy.yml's
				// appName, or a given --app-name or KEPLOY_APPNAME, which no
				// file overrides.
				named := viper.GetString("appName")
				merged := true
				if err := files.Merge(overridePath); err != nil {
					if cmd.Name() == "doctor" {
						// Same fallback as the unreadable base
						// file above: a malformed override must
						// not stop the probes. Explicit flags
						// still win over every file layer.
						c.logger.Warn("doctor: ignoring unreadable override config file and continuing with defaults",
							zap.String("file", overridePath), zap.Error(err))
						merged = false
					} else {
						errMsg := fmt.Sprintf("failed to merge override config file: %s", overridePath)
						utils.LogError(c.logger, err, errMsg)
						return errors.New(errMsg)
					}
				}
				if merged {
					// A blank or null appName in the override names no app, so it
					// is no choice, as a blank --app-name is none: keploy.yml's
					// appName names the run, not the folder with a warning that
					// keploy.yml names no app.
					if strings.TrimSpace(viper.GetString("appName")) == "" {
						viper.Set("appName", named)
					}
					c.logger.Info("merged override config file", zap.String("file", overridePath))
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				if cmd.Name() == "doctor" {
					c.logger.Warn("doctor: ignoring unstatable override config file and continuing with defaults",
						zap.String("file", overridePath), zap.Error(statErr))
				} else {
					errMsg := fmt.Sprintf("failed to stat override config file: %s", overridePath)
					utils.LogError(c.logger, statErr, errMsg)
					return errors.New(errMsg)
				}
			}
			IsConfigFileFound = true
		}
	}

	// 7) Unmarshal, with test.globalNoise as the files write it
	if err := files.Unmarshal(c.cfg); err != nil {
		if cmd.Name() == "doctor" {
			// A base file whose fields have the wrong types
			// reads fine as raw YAML and only fails here, at
			// typed decoding. Doctor ignores the app config:
			// warn and continue flags-only (whatever decoding
			// managed to fill stays unused by the probes)
			// rather than stopping the diagnosis.
			c.logger.Warn("doctor: ignoring undecodable config and continuing with defaults", zap.Error(err))
		} else {
			errMsg := "failed to unmarshal the config"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
	}

	// 8) Persist the path used
	c.cfg.ConfigPath = configPath
	c.configRead = true
	return nil
}

// dropBlankAppName drops an --app-name or a KEPLOY_APPNAME that is empty or
// blank, so that the run is named as if it were given no name: by
// keploy.yml's appName, else by its git repository, else by its folder
// (AppName). viper takes a given flag, then the env, over keploy.yml, so a
// blank one hid keploy.yml's appName, and the run was named after its folder
// with a warning that keploy.yml named no app. A blank name names no app, as
// a blank or null appName in keploy.yml does. The flag is set back to its
// default and marked not given, so viper, and any later read of the flag,
// sees none; the variable is unset for this process and the ones it starts.
// Each one dropped is said in a warning, but for an empty KEPLOY_APPNAME,
// which viper never read.
func dropBlankAppName(logger *zap.Logger, flags *pflag.FlagSet) {
	if f := flags.Lookup("app-name"); f != nil && f.Changed && strings.TrimSpace(f.Value.String()) == "" {
		logger.Warn(fmt.Sprintf("ignoring --app-name %q: a blank name is no name, so this run takes keploy.yml's appName, else its git repository's or its folder's name", f.Value.String()))
		// A string flag's Set takes any value.
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	if v := os.Getenv("KEPLOY_APPNAME"); v != "" && strings.TrimSpace(v) == "" {
		logger.Warn(fmt.Sprintf("ignoring KEPLOY_APPNAME %q: a blank name is no name, so this run takes keploy.yml's appName, else its git repository's or its folder's name", v))
		_ = os.Unsetenv("KEPLOY_APPNAME")
	}
}

// mockViperPrefix keeps `keploy mock record` flags out of the record.* config section, whose passThroughPorts holds rules, not ports.
func mockViperPrefix(cmd *cobra.Command) string {
	if cmd.Parent() != nil && cmd.Parent().Name() == "mock" {
		return "mock"
	}
	return ""
}

// mentionsDockerBinary reports whether the command actually invokes docker,
// as opposed to merely containing the word. Substring matching let
// "./run-docker.sh" through — a wrapper by any reading, and the exact naming
// convention a docker wrapper script uses.
func mentionsDockerBinary(command string) bool {
	fields := strings.Fields(strings.ToLower(command))
	for i, field := range fields {
		base := field
		if j := strings.LastIndex(base, "/"); j >= 0 {
			base = base[j+1:] // /usr/bin/docker -> docker
		}
		// The v1 binary takes any subcommand, so the name alone is enough.
		// podman-compose is the same shape.
		if base == "docker-compose" || base == "podman-compose" {
			return true
		}
		// A bare "docker" token is not enough: `npm run docker` runs a script
		// called docker. Require a subcommand that actually launches
		// something, which is what the docker-run mode rewrites,
		// and require it next: modifyDockerRun finds the run subcommand only
		// right after the engine word (or `container`), and would find none
		// in `docker --log-level=debug run`. Podman's CLI takes the same
		// subcommands and flags; whether this build can drive it is
		// refuseEngineCommand's to say.
		if (base == "docker" || base == "podman") && i+1 < len(fields) {
			switch fields[i+1] {
			case "run", "start", "compose", "container":
				return true
			}
		}
	}
	return false
}

// refuseEngineCommand refuses a command that starts its application in a
// container keploy cannot capture:
//
//   - one on a container engine this build cannot drive (engine.Unsupported);
//   - one keploy would run as a host process: an engine invocation, as the
//     command's application (engine.Invocation: a command that only starts
//     dependencies in containers runs its application on the host, and is
//     fine), that the kind detection does not spell out (sudo -E docker run,
//     /usr/bin/podman run, the engine's own flags before the subcommand, a
//     build before it, a subcommand keploy does not drive such as podman kube
//     play). That resolves to native, keploy runs the engine CLI as the
//     application, and the container it starts is out of sight: the run used
//     to end with nothing recorded, and no word why.
//
// Callers pass the command that will actually run (a base path or
// --from-container sets it aside, and then nothing is refused), and call it
// before anything that could need root or write the keploy folder, so the
// refusal never follows a sudo prompt.
//
// --cmd-type native as given, the user insisting the command runs on the
// host, lets both through. Any other explicit kind lets the second through:
// the user says it starts a container, and the docker path takes it as
// written.
func refuseEngineCommand(cmd *cobra.Command, command string) error {
	if command == "" {
		return nil
	}
	// The flag as given, not the type it resolved to: `--cmd-type=` resolves
	// by detection, which is native for exactly the spellings this catches.
	explicit := ""
	if cmd.Flags().Changed("cmd-type") {
		if v, err := cmd.Flags().GetString("cmd-type"); err == nil {
			explicit = strings.ToLower(strings.TrimSpace(v))
		}
	}
	if utils.CmdType(explicit) == utils.Native {
		return nil
	}
	// Retrying cannot help either way: the command, or the keploy running
	// it, has to change.
	kind := utils.CmdType(explicit)
	switch kind {
	case "":
		kind = utils.FindDockerCmd(command)
	case utils.DockerRun, utils.DockerStart, utils.DockerCompose, utils.FromContainer:
	default:
		return nil // not a kind: resolveCommandType says so, which is the mistake to fix
	}
	if utils.IsDockerCmd(kind) {
		// A container kind runs on the engine the command drives, detached
		// or not.
		if name := engine.Detect(command); !engine.Supported(name) {
			utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
			return engine.Unsupported(name)
		}
		return nil
	}
	if _, rest, err := utils.LeadingEnvAssignments(command); errors.Is(err, utils.ErrUnsupportedInlineEnvExpansion) && utils.FindDockerCmd(rest) == utils.DockerCompose {
		utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
		return err
	}
	name, ok := engine.Invocation(command)
	if !ok {
		return nil
	}
	if !engine.Supported(name) {
		utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
		return engine.Unsupported(name)
	}
	utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
	return fmt.Errorf("keploy captures a container's traffic only from a command that starts with "+
		"`%[1]s run`, `%[1]s compose` or `%[1]s-compose`, and this one would run as a host process, "+
		"where keploy captures nothing from the container it starts. Write the command that starts the "+
		"application that way: nothing in front of it (no sudo, path or wrapper) and no %[1]s option "+
		"before the subcommand. Or pass --cmd-type native if the application itself runs on the host", name)
}

// resolveCommandType decides the CommandType for a record/test run.
//
// Before #4399 this was unconditionally `FindDockerCmd(command)`, so the
// --cmd-type flag — defined, kebab-aliased, viper-bound and unmarshalled —
// was overwritten before anything read it. There was no way to tell keploy
// "this launches a container" when the launch is wrapped in a script or a
// Makefile target and the raw command string looks nothing like docker.
//
// Gated on Changed() rather than on the value being non-empty, because
// config/default.go ships cmdType: "native" in every generated keploy.yml —
// a non-empty check would read that baked-in default as a user choice and
// break docker auto-detection for everyone who never touched the flag.
//
// Deliberately command-line only. A cmdType in keploy.yml cannot be honoured
// even in principle: the sudo re-exec in main.go runs before any config is
// read (utils.ShouldReexecWithSudo, which this change teaches to read the
// flag out of os.Args), so a config-supplied docker type would decide the
// mode without the root privileges that mode needs. A docker value sitting
// in config is warned about rather than silently ignored, so the trap that
// made this flag inert for so long is at least visible.
func resolveCommandType(logger *zap.Logger, cmd *cobra.Command, command, configured string) (string, error) {
	kind, err := resolveCommandKind(logger, cmd, command, configured)
	if err == nil && utils.CmdType(kind) == utils.DockerStart {
		// Detected or given: it cannot work, so it is refused before
		// anything starts (and without a sudo prompt: ShouldReexecWithSudo
		// leaves it alone).
		utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
		return "", engine.StartUnsupported(engine.Detect(command))
	}
	return kind, err
}

// resolveCommandKind is resolveCommandType before the docker-start refusal.
func resolveCommandKind(logger *zap.Logger, cmd *cobra.Command, command, configured string) (string, error) {
	if cmd.Flags().Changed("cmd-type") {
		// Normalised the same way FindDockerCmd normalises what it matches
		// against, so `--cmd-type Docker-Compose` is not a fatal typo.
		explicit := strings.ToLower(strings.TrimSpace(configured))
		switch kind := utils.CmdType(explicit); kind {
		case utils.FromContainer:
			// --from-container is registered on the mock subcommands only, so
			// on record/test this value names a mode the caller has no way to
			// supply a container for. Refuse it where it cannot work rather
			// than resolving to a kind that fails later without saying why.
			if cmd.Flags().Lookup("from-container") == nil {
				return "", fmt.Errorf("--cmd-type %s is only supported by `keploy mock record` and `keploy mock replay`", utils.FromContainer)
			}
			return explicit, nil
		case utils.Native, utils.DockerRun, utils.DockerStart, utils.DockerCompose:
			// docker-run and docker-start need to REWRITE the command —
			// SetupDocker splices `--pid=container:…  --network=container:…`
			// into a `docker run` — and there is no way to do that to a
			// wrapper, nor an environment variable that achieves the same.
			// Point one at `make up` and modifyDockerRun either errors on
			// the token count or splices flags into the middle of the
			// wrapper. Refuse it here, where the message can say why.
			//
			// docker-compose has a way through: keploy's compose file is
			// handed over via COMPOSE_FILE and the command runs untouched,
			// so a wrapper is supported there (see App.SetupCompose).
			if (kind == utils.DockerRun || kind == utils.DockerStart) && command != "" &&
				!mentionsDockerBinary(command) {
				// The command by its program alone (AppCommand): validate logs
				// this error at ERROR, and its arguments carry the app's secrets.
				return "", fmt.Errorf(
					"--cmd-type %s has to rewrite the command to attach keploy's namespaces, "+
						"which is only possible on a literal docker command, and the %q command is not one. "+
						"Pass the underlying docker command with -c, or use --cmd-type %s if the "+
						"wrapper brings up a compose project",
					explicit, utils.NewAppCommand(command).Program(), utils.DockerCompose)
			}
			return explicit, nil
		case utils.Empty:
			// `--cmd-type=""` used to be silently overwritten by
			// auto-detection, so that is what it must keep doing. Rejecting
			// it would break scripts that pass it; preserving it would be
			// worse still — GetCommonServices reads "" as "not docker" and
			// leaves the docker client nil, while resolveKind reads it as
			// "detect", so a `--cmd-type= -c "docker compose up"` would
			// reach SetupCompose with a nil client and panic. Treat an
			// explicitly empty value as "not specified".
			return string(utils.FindDockerCmd(command)), nil
		default:
			return "", fmt.Errorf(
				"invalid --cmd-type value %q: allowed values are %q, %q, %q, %q, and %q",
				configured, utils.Native, utils.DockerRun, utils.DockerStart, utils.DockerCompose, utils.FromContainer)
		}
	}

	detected := utils.FindDockerCmd(command)
	// Only warn when it would actually have made a difference. A config that
	// merely agrees with auto-detection is not being ignored in any way the
	// user can observe, and warning on every such run would be noise.
	if kind := utils.CmdType(strings.ToLower(strings.TrimSpace(configured))); utils.IsDockerCmd(kind) &&
		kind != utils.FromContainer && kind != detected {
		logger.Warn("cmdType in the config file is not honoured; pass --cmd-type on the command line instead",
			zap.String("cmdType", configured),
			zap.String("using", string(detected)),
			zap.String("reason", "the privilege decision happens before any config file is read"))
	}
	return string(detected), nil
}

// reportFormatSource says where the effective --format value came from, so the
// two callers can react differently to an invalid one: a value the user typed
// is a mistake worth stopping for, a stale value in keploy.yml is not.
type reportFormatSource int

const (
	// reportFormatFromNone: this command has no report format at all.
	reportFormatFromNone reportFormatSource = iota
	// reportFormatFromFlag: --format was explicitly passed.
	reportFormatFromFlag
	// reportFormatFromConfig: the value came from keploy.yml /
	// KEPLOY_REPORT_FORMAT.
	reportFormatFromConfig
	// reportFormatFromDefault: the flag's own default.
	reportFormatFromDefault
)

// resolvedReportFormat returns the EFFECTIVE `keploy report --format` value
// for this invocation — normalised (lower-cased, trimmed) but deliberately NOT
// validated — together with where it came from.
//
// Precedence mirrors every other keploy setting: an explicitly passed flag
// wins, otherwise the value PreProcessFlags already resolved from keploy.yml /
// KEPLOY_REPORT_FORMAT, otherwise the flag's own default.
//
// cfgFormat is the config-resolved value (c.cfg.Report.Format). It has to be
// consulted HERE and not only in the report arm: the two decisions that keep
// stdout clean happen at the top of ValidateFlags, so a user with
// `report: {format: json}` in keploy.yml would otherwise get the logo, the
// version line and every zap record on stdout ahead of their NDJSON.
//
// Scoped to `keploy report` by NAME as well as by flag presence. Only that
// command's stdout is a report document, and only it registers --format in the
// OSS tree — but cli/provider is shared with the enterprise binary, where any
// command that later grows an unrelated --format flag whose value happens to
// be "json" or "junit" would otherwise silently suppress its logo and push its
// logs to stderr. The keploy.yml `report.format` key is scoped the same way:
// for `keploy test` the answer is "" even when the config carries a format.
func resolvedReportFormat(cmd *cobra.Command, cfgFormat string) (string, reportFormatSource) {
	if cmd.Name() != reportCmdName || cmd.Flags().Lookup("format") == nil {
		return "", reportFormatFromNone
	}
	if !cmd.Flags().Changed("format") {
		if v := strings.ToLower(strings.TrimSpace(cfgFormat)); v != "" {
			return v, reportFormatFromConfig
		}
	}
	format, err := cmd.Flags().GetString("format")
	if err != nil {
		return "", reportFormatFromNone
	}
	source := reportFormatFromDefault
	if cmd.Flags().Changed("format") {
		source = reportFormatFromFlag
	}
	return strings.ToLower(strings.TrimSpace(format)), source
}

// validateReportFormat resolves --format and applies the SOURCE-DEPENDENT
// failure policy.
//
// A value the user typed is a mistake worth stopping for: they asked for
// something keploy cannot produce, and silently giving them a text report
// instead is worse than an error.
//
// A value sitting in keploy.yml is not. `report.format` ships in every
// generated keploy.yml and was DEAD until this release, so anyone who set it
// wrong got no feedback that it was wrong — exactly the population that would
// be upgraded into a hard exit 1 on a command that used to work, with an error
// naming a flag they never passed. One WARN naming the file, then text.
func (c *CmdConfigurator) validateReportFormat(cmd *cobra.Command) error {
	format, source := resolvedReportFormat(cmd, c.cfg.Report.Format)
	if format == "" {
		format = config.ReportFormatText
	}
	switch format {
	case config.ReportFormatText, config.ReportFormatJUnit, config.ReportFormatJSON:
		c.cfg.Report.Format = format
		return nil
	}
	if source == reportFormatFromConfig {
		c.logger.Warn("ignoring invalid report.format in the keploy config file; falling back to text",
			zap.String("value", format),
			zap.String("allowed", "text, junit, json"))
		c.cfg.Report.Format = config.ReportFormatText
		return nil
	}
	return fmt.Errorf("invalid --format value %q: allowed values are 'text', 'junit' and 'json'", format)
}

// isMachineReadableOutput reports whether this invocation's STDOUT is a
// machine-readable document that must not be polluted with the logo, the
// version line or zap records.
//
// Two independent sources say so:
//   - the global --json flag (already resolved into jsonOutput by the caller);
//   - `keploy report --format json|junit`, whose stdout is NDJSON / JUnit XML.
func isMachineReadableOutput(cmd *cobra.Command, cfgFormat string, jsonOutput bool) bool {
	if jsonOutput {
		return true
	}
	format, _ := resolvedReportFormat(cmd, cfgFormat)
	return config.IsMachineReportFormat(format)
}

// reportCmdName is the only command whose stdout is a report document, and so
// the only one whose --format value can make stdout machine-readable.
const reportCmdName = "report"

// keployFolder turns a --path value into <path>/keploy, the folder keploy keeps
// its tests, mocks and reports in, and refuses a file there
// (utils.EnsureKeployPathIsFolder). Every command in this file that works in
// that folder resolves it here and nowhere else. A command that skipped the
// check failed later with "readdirent <path>/keploy: not a directory", or did
// nothing, and exited 0.
//
// On a refusal it returns "": callers assign the result to cfg.Path, and main
// restores the ownership of whatever cfg.Path names after the command.
func (c *CmdConfigurator) keployFolder(path string) (string, error) {
	folder, err := c.keployFolderPath(path)
	if err != nil {
		return "", err
	}
	if err := utils.EnsureKeployPathIsFolder(folder); err != nil {
		utils.LogError(c.logger, err, "cannot use the keploy folder")
		return "", err
	}
	return folder, nil
}

// keployFolderPath is keployFolder's resolution alone, with no look at what is
// there. Only a run that never reads or writes the folder uses it directly:
// `report --report-path <file>` reads that one file and nothing else, so a
// file at <path>/keploy -- the downloaded binary, say -- is no reason to
// refuse it. cfg.Path still gets the folder, as before the check existed:
// the stores are built from it whether or not the run opens them.
func (c *CmdConfigurator) keployFolderPath(path string) (string, error) {
	absPath, err := utils.GetAbsPath(path)
	if err != nil {
		utils.LogError(c.logger, err, "error while getting absolute path")
		return "", errors.New("failed to get the absolute path")
	}
	return absPath + "/keploy", nil
}

func (c *CmdConfigurator) ValidateFlags(ctx context.Context, cmd *cobra.Command) error {
	// The calls keploy.yaml declares shared apply to every mock this process
	// derives the lifetime of (loading a recording to replay it), and travel
	// with the derived lifetime to the agent.
	models.SetSessionCalls(c.cfg.SessionCalls)
	for i, rule := range c.cfg.SessionCalls {
		if problem := rule.Problem(); problem != "" {
			c.logger.Warn("a sessionCalls rule in keploy.yaml matches no call",
				zap.Int("rule", i),
				zap.String("host", rule.Host),
				zap.String("problem", problem),
				zap.String("next_step", "name the call's host as its request does, for example host: auth.example.com or host: auth.example.com:8443, and narrow it with method and path or pathPrefix"))
		}
	}
	// A worker-mock rule that does not validate matches nothing. keploy
	// record, the one command that applies the rules, refuses it, so a typo
	// is told now, not found when a cold worker misses its call; every other
	// command says so and goes on.
	if problems := models.ValidateWorkerMockRules(c.cfg.Record.WorkerMocks); len(problems) > 0 {
		const fix = "fix the rules (each needs a kind keploy records and at least one match key that kind reads) or remove them"
		// Each problem by the rule's number and what is wrong, its quoted
		// parts by their size: an id or a pattern can hold a path or a
		// value, and both the refusal and the warning are logged.
		for i, p := range problems {
			problems[i] = utils.WithholdQuoted(p)
		}
		if isKeployRecord(cmd) {
			return fmt.Errorf("record.workerMocks in keploy.yaml: %s; %s", strings.Join(problems, "; "), fix)
		}
		c.logger.Warn("record.workerMocks in keploy.yaml has rules keploy record will refuse",
			zap.Strings("problems", problems), zap.String("next_step", fix))
	}

	// keploy mock record does not apply worker-mock rules: said, so a user
	// who wrote them does not take their absence for a miss of theirs.
	if len(c.cfg.Record.WorkerMocks) > 0 && cmd.Name() == "record" && !isKeployRecord(cmd) {
		c.logger.Warn("record.workerMocks in keploy.yaml is applied by keploy record only; this recording marks no worker mocks",
			zap.Int("rules", len(c.cfg.Record.WorkerMocks)))
	}

	// The --json flag isn't registered on every subcommand (record / agent
	// don't define it in enterprise builds), so Lookup + fallback avoids
	// an early-return that would skip every subsequent validation step
	// below (including the agent-mode wiring that the agent subprocess
	// needs — without it, the agent starts up with mode="").
	jsonOutput := false
	if cmd.Flags().Lookup("json") != nil {
		if v, err := cmd.Flags().GetBool("json"); err == nil {
			jsonOutput = v
		} else {
			utils.LogError(c.logger, err, "failed to get the json flag")
		}
	}
	c.cfg.JSONOutput = jsonOutput

	// --format has to be read HERE, next to --json, not in the `report` arm
	// several hundred lines below: the two decisions that keep stdout clean
	// (redirect the logger to stderr, suppress the logo + version line)
	// happen right now. Gating them on --json alone left
	// `keploy report --format json|junit` writing the ANSI logo, the
	// "version: <v>" line and every zap INFO record onto stdout ahead of the
	// document, so `keploy report --format json 2>/dev/null | jq` could never
	// parse. --format is still VALIDATED in the report arm; this read is
	// deliberately permissive so an invalid value falls through to that
	// error path rather than being rejected twice.
	machine := isMachineReadableOutput(cmd, c.cfg.Report.Format, c.cfg.JSONOutput)

	// Machine-readable stdout: send logs to stderr so they can't contaminate
	// the document. RedirectToStderr also moves the package-level sink, so a
	// later logger rebuild (--debug, --disable-ansi, agent mode) cannot put
	// them back on stdout.
	if machine {
		logger, err := log.RedirectToStderr()
		if err == nil {
			*c.logger = *logger
		}
		// Nor does such a run keep a log file: the `logs:` line that names it
		// is PrintLogo's, which a document on stdout has no room for, and a
		// file nobody is told about is one a killed run leaves in the temp
		// directory for nobody to find. main created none where its early
		// read of the command line saw this (WantsMachineOutput); a log a
		// spelling that read missed is closed here, so no later line reaches
		// it, and removed. The lines logged so far are on the console
		// (stderr), as every later one is.
		if err := log.CloseLogFile(utils.LogFile); err != nil {
			c.logger.Debug("failed to remove the log file of a run with machine-readable output", zap.Error(err))
		}
		utils.LogFile = nil
	}

	// A KEPLOY_PROVEN keploy cannot read would otherwise mean "off" without a
	// word, and run a staging lane on the old paths. Checked after the logger
	// moved to stderr for machine-readable output, so the refusal never lands
	// in a document. Not for the agent: its switch comes from its --proven flag
	// alone, and its own environment is ignored (see the agent arm below).
	if cmd.Name() != "agent" {
		if err := provenswitch.Validate(); err != nil {
			utils.LogError(c.logger, err, "refusing to start")
			return err
		}
	}

	disableAnsi, _ := (cmd.Flags().GetBool("disable-ansi"))
	// Skip printing logo for agent command to avoid duplicate logos in native mode
	if cmd.Name() != "agent" && !machine {
		PrintLogo(log.PrimarySink(), disableAnsi)
	}
	if c.cfg.Debug {
		logger, err := log.ChangeLogLevel(zap.DebugLevel)
		*c.logger = *logger
		if err != nil {
			errMsg := "failed to change log level"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
	}
	if cmd.Name() != "agent" {
		warnRemovedAgentReadyTimeout(c.logger)
	}

	if c.cfg.Record.BasePath != "" {
		port, err := pkg.ExtractPort(c.cfg.Record.BasePath)
		if err != nil {
			errMsg := "failed to extract port from base URL"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Port = port
		c.cfg.E2E = true
	}

	// Add mode to logger for agent command to differentiate agent logs from client logs
	if cmd.Name() == "agent" {
		logger, err := log.AddMode(cmd.Name())
		*c.logger = *logger
		if err != nil {
			errMsg := "failed to add mode to logger"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
	}

	if c.cfg.EnableTesting {
		// Add mode to logger to debug the keploy during testing
		if cmd.Name() != "agent" { // Skip if already added for agent
			logger, err := log.AddMode(cmd.Name())
			*c.logger = *logger
			if err != nil {
				errMsg := "failed to add mode to logger"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
		}
		c.cfg.DisableTele = true
	}
	// DisableTele is final here: the flag over keploy.yml over the default,
	// and --enable-testing. A crash report is telemetry and carries this
	// run's whole log, so its client starts only now, and only with telemetry
	// on; in the agent too, which runs this with the --disable-tele its
	// launcher handed it. A command that read neither (config runs
	// ValidateFlags alone) holds the default, not the user's answer, and
	// starts none.
	if c.configRead {
		utils.ResolveCrashReports(c.logger, c.cfg.DisableTele)
	}

	if c.cfg.DisableANSI {
		logger, err := log.ChangeColorEncoding()
		models.IsAnsiDisabled = true
		*c.logger = *logger
		if err != nil {
			errMsg := "failed to change color encoding"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.logger.Info("Color encoding is disabled")
	}

	// Under the proven switch a deleted setting's flag is unknown, and its
	// keploy.yml key is ignored, with one notice (U18, deleted.go). Not for
	// the agent: its CLI forwards no deleted flag.
	if cmd.Name() != "agent" {
		if err := c.checkDeletedSettings(cmd); err != nil {
			utils.LogError(c.logger, err, "refusing a deleted flag")
			return err
		}
	}

	// Validate --storage-format flag (applies to all commands via persistent flag)
	c.cfg.StorageFormat = strings.ToLower(strings.TrimSpace(c.cfg.StorageFormat))
	if c.cfg.StorageFormat == "" {
		c.cfg.StorageFormat = "yaml"
	}
	switch c.cfg.StorageFormat {
	case "yaml", "json":
		// valid
	default:
		return fmt.Errorf("invalid --storage-format value %q: allowed values are 'yaml' and 'json'", c.cfg.StorageFormat)
	}

	if cmd.Name() == "test" {
		schemaMatch, _ := cmd.Flags().GetBool("schema-match")
		if schemaMatch {
			// since schemaMatch is not being set in the config from the flag, we are setting it here
			c.cfg.Test.SchemaMatch = schemaMatch
		}
	}

	// The config as a -debug capture needs it, with what can carry a
	// credential redacted: the app's command line (an inline -e TOKEN=...),
	// test.mongoPassword, the health URL (a token in its query), and
	// record.workerMocks' rules (their patterns name paths, statements and
	// keys, which can hold a value), counted. An in-memory compose file is
	// never dumped (json:"-"; its size here). redactedCfg is a shallow copy:
	// the live config is untouched.
	redactedCfg := *c.cfg
	redactedCfg.Command = utils.RedactCommandLine(redactedCfg.Command)
	if redactedCfg.Test.MongoPassword != "" {
		redactedCfg.Test.MongoPassword = "****"
	}
	if redactedCfg.Test.HealthURL != "" {
		redactedCfg.Test.HealthURL = utils.RedactCommandLine(redactedCfg.Test.HealthURL)
	}
	workerMockRules := len(redactedCfg.Record.WorkerMocks)
	redactedCfg.Record.WorkerMocks = nil
	c.logger.Debug("config has been initialised", zap.String("for cmd", cmd.Name()), zap.Any("config", redactedCfg), zap.Int("in-memory compose bytes", len(redactedCfg.InMemoryCompose)), zap.Int("worker-mock rules", workerMockRules))

	// `keploy mock record` / `keploy mock replay` validation runs on its own
	// path (see addMockFlags) — the subcommands are named "record"/"replay".
	if cmd.Parent() != nil && cmd.Parent().Name() == "mock" {
		return c.validateMockFlags(ctx, cmd)
	}

	switch cmd.Name() {

	case "report":
		path, err := cmd.Flags().GetString("path")
		if err != nil {
			errMsg := "failed to get the path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

		testSets, err := cmd.Flags().GetStringSlice("test-sets")
		if err != nil {
			errMsg := "failed to get the test-sets"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		config.SetSelectedTestSets(c.cfg, testSets)

		reportPath, err := cmd.Flags().GetString("report-path")
		if err != nil {
			errMsg := "failed to get the report path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

		// validate the report path if provided
		if reportPath != "" {

			//convert to absolute path
			reportPath, err = utils.GetAbsPath(reportPath)
			if err != nil {
				errMsg := "failed to get the absolute report path"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			fi, statErr := os.Stat(reportPath)
			if statErr != nil {
				errMsg := fmt.Sprintf("failed to stat report-path %q", reportPath)
				utils.LogError(c.logger, statErr, errMsg)
				return errors.New(errMsg)
			}
			if fi.IsDir() {
				errMsg := fmt.Sprintf("report-path must point to a file, not a directory: %q", reportPath)
				utils.LogError(c.logger, nil, errMsg)
				return errors.New(errMsg)
			}
		}

		c.cfg.Report.ReportPath = reportPath

		// With --report-path the report is that one file (GenerateReport reads
		// it and nothing else), so what sits at <path>/keploy does not matter.
		// Without it, the report comes from the keploy folder, which has to be
		// one.
		if reportPath != "" {
			c.cfg.Path, err = c.keployFolderPath(path)
		} else {
			c.cfg.Path, err = c.keployFolder(path)
		}
		if err != nil {
			return err
		}

		// whether to print entire body for comparison
		fb, err := cmd.Flags().GetBool("full")
		if err != nil {
			errMsg := "failed to get the full flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

		c.cfg.Report.ShowFullBody = fb

		summary, err := cmd.Flags().GetBool("summary")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get the summary flag")
			return errors.New("failed to get the summary flag")
		}
		c.cfg.Report.Summary = summary

		tcIDs, err := cmd.Flags().GetStringSlice("test-case")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get the test-case flag")
			return errors.New("failed to get the test-case flag")
		}
		// Allow comma-separated or repeated flags
		cleaned := make([]string, 0, len(tcIDs))
		for _, x := range tcIDs {
			for _, y := range strings.Split(x, ",") {
				y = strings.TrimSpace(y)
				if y != "" {
					cleaned = append(cleaned, y)
				}
			}
		}
		c.cfg.Report.TestCaseIDs = cleaned

		// Resolved, not read raw: an unconditional overwrite from the flag
		// clobbered whatever PreProcessFlags had loaded from keploy.yml, so
		// the `report.format` yaml/mapstructure key was silently dead. Same
		// resolver the stdout-cleanliness decision at the top of this function
		// uses, so the two can never disagree about which format is in effect.
		if err := c.validateReportFormat(cmd); err != nil {
			return err
		}
	case "diff":
		path, err := cmd.Flags().GetString("path")
		if err != nil {
			errMsg := "failed to get the path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		if c.cfg.Path, err = c.keployFolder(path); err != nil {
			return err
		}

		testSets, err := cmd.Flags().GetStringSlice("test-sets")
		if err != nil {
			errMsg := "failed to get the test-sets"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		config.SetSelectedTestSets(c.cfg, testSets)

	case "sanitize":
		path, err := cmd.Flags().GetString("path")
		if err != nil {
			errMsg := "failed to get the path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		if c.cfg.Path, err = c.keployFolder(path); err != nil {
			return err
		}

		testSets, err := cmd.Flags().GetStringSlice("test-sets")
		if err != nil {
			errMsg := "failed to get the test-sets"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		// The selection is -t's alone: keploy.yml's test.selectedTests does
		// not reach keploy sanitize, which refuses every name -t gives that
		// is not recorded (Tools.refuseUnrecorded).
		config.SetSelectedTests(c.cfg, testSets)

	case "generate", "download":
		path, err := cmd.Flags().GetString("path")
		if err != nil {
			errMsg := "failed to get the path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

		if c.cfg.Path, err = c.keployFolder(path); err != nil {
			return err
		}
		c.cfg.Contract.Path = c.cfg.Path

		services, err := cmd.Flags().GetStringSlice("services")
		if err != nil {
			errMsg := "failed to get the services"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		config.SetSelectedServices(c.cfg, services)

		selectedTests, err := cmd.Flags().GetStringSlice("tests")
		if err != nil {
			errMsg := "failed to get the tests"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		config.SetSelectedContractTests(c.cfg, selectedTests)

		if cmd.Name() == "download" {
			c.cfg.Contract.Driven, err = cmd.Flags().GetString("driven")
			if err != nil {
				errMsg := "failed to get the driven flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

		}

	case "config":
		path, err := cmd.Flags().GetString("path")
		if err != nil {
			errMsg := "failed to get the path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Path, err = utils.GetAbsPath(path)
		if err != nil {
			errMsg := "failed to get the absolute path"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
	case "record", "test":
		if cmd.Parent() != nil && cmd.Parent().Name() == "contract" {
			path, err := cmd.Flags().GetString("path")
			if err != nil {
				errMsg := "failed to get the path"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			if c.cfg.Path, err = c.keployFolder(path); err != nil {
				return err
			}
			c.cfg.Contract.Path = c.cfg.Path

			services, err := cmd.Flags().GetStringSlice("services")
			if err != nil {
				errMsg := "failed to get the services"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			config.SetSelectedServices(c.cfg, services)

			c.cfg.Contract.Download, err = cmd.Flags().GetBool("download")
			if err != nil {
				errMsg := "failed to get the download flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Contract.Generate, err = cmd.Flags().GetBool("generate")
			if err != nil {
				errMsg := "failed to get the generate flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Contract.Driven, err = cmd.Flags().GetString("driven")
			if err != nil {
				errMsg := "failed to get the driven flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			return nil
		}

		// Under the proven switch mock.real replaces every setting that made
		// calls live (U18): their flags are refused here, their keploy.yml
		// keys dropped at the end of this case.
		if err := refusePassthroughFlags(cmd, passthroughFlags...); err != nil {
			utils.LogError(c.logger, err, "refusing a deleted passthrough flag")
			return err
		}
		if cmd.Name() == "test" {
			if err := refuseHealthPollTimeout(cmd); err != nil {
				utils.LogError(c.logger, err, "refusing a deleted readiness flag")
				return err
			}
			allowEgress, err := models.NormalizeAllowEgress(c.cfg.Test.AllowEgress)
			if err != nil {
				utils.LogError(c.logger, err, "refusing test.allowEgress")
				return err
			}
			c.cfg.Test.AllowEgress = allowEgress
		}

		// Before the command type: refusing an engine does not depend on it,
		// and the --cmd-type checks would otherwise answer a podman command
		// with a docker message. A base path sets the command aside below:
		// nothing runs it.
		runs := c.cfg.Command
		if c.cfg.Test.BasePath != "" {
			runs = ""
		}
		if err := refuseEngineCommand(cmd, runs); err != nil {
			return err
		}

		// set the command type
		commandType, err := resolveCommandType(c.logger, cmd, c.cfg.Command, c.cfg.CommandType)
		if err != nil {
			return err
		}
		c.cfg.CommandType = commandType
		if (c.cfg.CommandType == string(utils.Native) || c.cfg.CommandType == string(utils.Empty)) && !nativeCommandSupportedHere() {
			return nativeUnsupportedError(runtime.GOOS, runtime.GOARCH)
		}
		// memory-limit non-Docker gate is applied after flag parsing below

		// empty the command if base path is provided, because no need of command even if provided
		if c.cfg.Test.BasePath != "" {
			c.cfg.CommandType = string(utils.Empty)
			c.cfg.Command = ""
		}

		if c.cfg.GenerateGithubActions && utils.CmdType(c.cfg.CommandType) != utils.Empty {
			defer utils.GenerateGithubActions(c.logger, c.cfg.Command)
		}
		if c.cfg.InDocker {
			c.logger.Info("detected that Keploy is running in a docker container")
			if len(c.cfg.Path) > 0 {
				curDir, err := os.Getwd()
				if err != nil {
					errMsg := "failed to get current working directory"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
				if strings.Contains(c.cfg.Path, "..") {

					c.cfg.Path, err = utils.GetAbsPath(filepath.Clean(c.cfg.Path))
					if err != nil {
						return fmt.Errorf("failed to get the absolute path from relative path: %w", err)
					}

					relativePath, err := filepath.Rel(curDir, c.cfg.Path)
					if err != nil {
						errMsg := "failed to get the relative path from absolute path"
						utils.LogError(c.logger, err, errMsg)
						return errors.New(errMsg)
					}
					if relativePath == ".." || strings.HasPrefix(relativePath, "../") {
						errMsg := "path provided is not a subdirectory of current directory. Keploy only supports recording testcases in the current directory or its subdirectories"
						utils.LogError(c.logger, err, errMsg, zap.String("path:", c.cfg.Path))
						return errors.New(errMsg)
					}
				}
			}
			// check if the buildDelay is less than 30 seconds
			if time.Duration(c.cfg.BuildDelay)*time.Second <= 30*time.Second {
				c.logger.Info(fmt.Sprintf("buildDelay is set to %v, incase your docker container takes more time to build use --buildDelay to set custom delay", c.cfg.BuildDelay))
				c.logger.Info(LogExample(BuildDelayExample(cmd.Name())))
			}
			// Compare the resolved TYPE, not the raw command string — the
			// latter is never equal to a CmdType, so this gate never fired
			// and the missing --container-name surfaced much later, as
			// "container name not found" from SetupCompose, after the sudo
			// re-exec and agent start. It matters more now: a wrapper
			// command has no container name to parse out of it, so this is
			// the only place the user can be told what to pass.
			if utils.CmdType(c.cfg.CommandType) == utils.DockerCompose {
				if c.cfg.ContainerName == "" {
					utils.LogError(c.logger, nil, "Couldn't find containerName")
					c.logger.Info(LogExample(ComposeExample(cmd.Name())))
					return errors.New("missing required --container-name flag or containerName in config file")
				}
			}
		}

		if c.cfg.Path, err = c.keployFolder(c.cfg.Path); err != nil {
			return err
		}

		// Check and fix keploy folder permissions for native mode only
		// (handles root-owned files from older sudo-based versions)
		// Docker commands use sudo re-exec, so they run as root and don't need this
		// Use the resolved type, not a second derivation from the command
		// string — otherwise an explicit --cmd-type docker-* would still be
		// treated as native here and prompt for sudo it does not need.
		cmdType := utils.CmdType(c.cfg.CommandType)
		if !utils.IsDockerCmd(cmdType) {
			// Native mode: fix permissions immediately (this caches sudo credentials)
			if err := utils.EnsureKeployFolderPermissions(cmd.Context(), c.logger, c.cfg.Path); err != nil {
				utils.LogError(c.logger, err, "failed to ensure keploy folder permissions")
				return err
			}
		}

		// handle the app command
		if c.cfg.Command == "" {
			if !alreadyRunning(cmd.Name(), c.cfg.Test.BasePath) {
				return errNoCommand
			}
		}

		bypassPorts, err := cmd.Flags().GetUintSlice("passThroughPorts")
		if err != nil {
			errMsg := "failed to read the ports of outgoing calls to be ignored"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		if !provenswitch.On() {
			// Under the switch the flag is refused above, and its keploy.yml
			// default (bypassRules) is dropped below.
			config.SetByPassPorts(c.cfg, bypassPorts)
		}

		if cmd.Name() == "record" {
			metadata, err := cmd.Flags().GetString("metadata")
			if err != nil {
				errMsg := "failed to get the metadata flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Record.Metadata = metadata

			if cmd.Flags().Changed("memory-limit") {
				memoryLimit, err := cmd.Flags().GetUint64("memory-limit")
				if err != nil {
					utils.LogError(c.logger, err, "failed to get the memory-limit flag")
					return fmt.Errorf("failed to get memory-limit flag: %w", err)
				}
				c.cfg.Record.MemoryLimit = memoryLimit
			}
			if _, err := memoryguard.LimitBytes(c.cfg.Record.MemoryLimit); err != nil {
				utils.LogError(c.logger, err, "invalid memory limit for keploy agent")
				return err
			}
			if c.cfg.Record.MemoryLimit > 0 {
				cmdType := utils.CmdType(c.cfg.CommandType)
				if cmdType != utils.DockerRun && cmdType != utils.DockerCompose {
					c.logger.Info("memory-limit is only supported for docker run and docker compose recording; ignoring it for this command type",
						zap.String("cmd-type", c.cfg.CommandType))
					c.cfg.Record.MemoryLimit = 0
				}
			}

			enableSampling, err := cmd.Flags().GetInt("enable-sampling")
			if err != nil {
				errMsg := "failed to get the enable-sampling flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Record.EnableSampling = enableSampling

			// Resolve record-buffer values: flag overrides yaml, env
			// overrides flag. Range validation and clamping live in
			// clampRecordBuffer (pkg/agent/proxy/proxy.go); only the
			// cross-check against MemoryLimit happens here so the user
			// gets fast feedback at the CLI surface.
			if err := c.resolveRecordBufferUint64(cmd, "max-memory-per-conn", "KEPLOY_RECORD_MAX_MEMORY_PER_CONN", &c.cfg.Record.RecordBuffer.MaxMemoryPerConnection); err != nil {
				return err
			}
			if err := c.resolveRecordBufferInt(cmd, "queue-size", "KEPLOY_RECORD_QUEUE_SIZE", &c.cfg.Record.RecordBuffer.QueueSize); err != nil {
				return err
			}
			if err := c.resolveRecordBufferDuration(cmd, "consumer-stall-grace", "KEPLOY_RECORD_CONSUMER_STALL_GRACE", &c.cfg.Record.RecordBuffer.ConsumerStallGrace); err != nil {
				return err
			}
			if err := c.resolveRecordBufferDuration(cmd, "half-close-grace", "KEPLOY_RECORD_HALF_CLOSE_GRACE", &c.cfg.Record.RecordBuffer.HalfCloseGrace); err != nil {
				return err
			}

			// Cross-check: a single connection's recording buffer must
			// not exceed the docker container's memory limit. Otherwise
			// even one large response can OOM-kill the agent before any
			// concurrency. Mirrors k8s-proxy's ApplyRecordConfig — both
			// produce the same UX (fail at config time, not at runtime)
			// with a UI-aligned error string. Record.MemoryLimit is in
			// MB and is only meaningful for docker run / docker compose
			// (zeroed earlier for native runs), so we gate on >0 to
			// skip native runs where this comparison is moot.
			if c.cfg.Record.MemoryLimit > 0 && c.cfg.Record.RecordBuffer.MaxMemoryPerConnection > 0 {
				memBytes := c.cfg.Record.MemoryLimit * 1024 * 1024
				if c.cfg.Record.RecordBuffer.MaxMemoryPerConnection > memBytes {
					return fmt.Errorf("Max Memory Per API Call (%d MB) cannot exceed the Keploy Agent Memory Limit (%d MB).",
						bytesToMBCeil(c.cfg.Record.RecordBuffer.MaxMemoryPerConnection),
						c.cfg.Record.MemoryLimit)
				}
			}
		}

		if cmd.Name() == "test" {
			//check if the keploy folder exists
			//check if the keploy folder exists
			if _, err := os.Stat(c.cfg.Path); os.IsNotExist(err) {
				recordCmd := models.HighlightGrayString("keploy record")
				c.logger.Info(fmt.Sprintf("No test-sets found. Please record testcases using %s command", recordCmd))
				c.logger.Info("Example: " + RecordExample(utils.CmdType(c.cfg.CommandType)))
				// Returned, not os.Exit(1): the run ends through main, whose
				// deferred calls remove its temp log (ErrNoTestSets).
				return ErrNoTestSets
			}

			testSets, err := cmd.Flags().GetStringSlice("testsets")
			if err != nil {
				errMsg := "failed to get the testsets"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			if len(testSets) != 0 {
				config.SetSelectedTests(c.cfg, testSets)
			}
			// Whether the selection is this command line's own: with the
			// proven switch off, a name it gives that is not recorded fails
			// the run, and one keploy.yml inherited is left out with a
			// warning (Replayer.selectTestSets). -t "" names nothing.
			c.cfg.Test.SelectedFromCommandLine = cmd.Flags().Changed("testsets") && len(config.TestSetNames(testSets)) > 0
			// Whether the bound on the app's answer is the user's own
			// (config.Test.APITimeoutSet): the flag, or keploy.yml.
			c.cfg.Test.APITimeoutSet = cmd.Flags().Changed("api-timeout") ||
				viper.InConfig("test.apiTimeout") && !c.generatedAPITimeout()

			// get disable-mapping flag value
			if cmd.Flags().Changed("disable-mapping") || !viper.IsSet("disableMapping") {
				disableMapping, err := cmd.Flags().GetBool("disable-mapping")
				if err != nil {
					errMsg := "failed to get the disable-mapping flag"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
				c.cfg.DisableMapping = disableMapping
			}

			retryPassing, err := cmd.Flags().GetBool("retry-passing-test")
			if err != nil {
				errMsg := "failed to get the retry-passing-test flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.RetryPassing = retryPassing

			c.cfg.Test.DisableAutoHeaderNoise, err = cmd.Flags().GetBool("disableAutoHeaderNoise")
			if err != nil {
				errMsg := "failed to read the --disableAutoHeaderNoise flag; check the flag name with --help and confirm this command supports it"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			// Both spellings are read and OR-ed. --schema-noise-* is the
			// deprecated name kept working for existing scripts and CI jobs;
			// --mock-noise-* is canonical. Neither can express "explicitly
			// off" as distinct from "unset", so OR-ing loses nothing and means
			// a user who passes either one gets the behaviour they asked for.
			//
			// Both are guarded on Changed||!IsSet for the same reason strict
			// below is: AddFlags captured each flag's default from a ZERO
			// config, and viper.Unmarshal fills c.cfg from keploy.yml only
			// afterwards. An unguarded read therefore overwrites a yaml-only
			// value with the flag's stale default — so `test.schemaNoise-
			// Detection: true` in keploy.yml silently stopped working. That was
			// already true of the deprecated key before this change; fixing it
			// here because a rename whose whole claim is "your existing
			// keploy.yml keeps working" cannot ship with that hole open.
			if cmd.Flags().Changed("schema-noise-detection") || !viper.IsSet("test.schemaNoiseDetection") {
				c.cfg.Test.SchemaNoiseDetection, err = cmd.Flags().GetBool("schema-noise-detection")
				if err != nil {
					errMsg := "failed to read the --schema-noise-detection flag; check the flag name with --help and confirm this command supports it"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}
			if cmd.Flags().Changed("mock-noise-detection") || !viper.IsSet("test.mockNoiseDetection") {
				c.cfg.Test.MockNoiseDetection, err = cmd.Flags().GetBool("mock-noise-detection")
				if err != nil {
					errMsg := "failed to read the --mock-noise-detection flag; check the flag name with --help and confirm this command supports it"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}

			// Only let the flag override when it was explicitly passed or
			// the config file doesn't set the key — otherwise the flag's
			// default would silently clobber a yaml-only configuration
			// (same guard pattern as disable-mapping above).
			if cmd.Flags().Changed("schema-noise-strict") || !viper.IsSet("test.schemaNoiseStrict") {
				c.cfg.Test.SchemaNoiseStrict, err = cmd.Flags().GetBool("schema-noise-strict")
				if err != nil {
					errMsg := "failed to read the --schema-noise-strict flag; check the flag name with --help and confirm this command supports it"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}
			if cmd.Flags().Changed("mock-noise-strict") || !viper.IsSet("test.mockNoiseStrict") {
				c.cfg.Test.MockNoiseStrict, err = cmd.Flags().GetBool("mock-noise-strict")
				if err != nil {
					errMsg := "failed to read the --mock-noise-strict flag; check the flag name with --help and confirm this command supports it"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}
			// Reconcile once, here, so every later reader sees one answer
			// regardless of which spelling the user or their keploy.yml used.
			c.cfg.Test.NormalizeMockNoise()

			// enforce that the test-sets are provided when --must-pass is set to true
			// to prevent accidental deletion of failed testcases in testsets which was due to application changes
			// and not due to flakiness or our internal issue.
			mustPass, err := cmd.Flags().GetBool("must-pass")
			if err != nil {
				errMsg := "failed to get the must-pass flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}

			if mustPass {
				c.cfg.Test.SkipCoverage = true
			}

			// in mustpass mode, set the maxFlakyChecks count to 3 explicitly,
			// if it is not set through cmd flag.
			if mustPass && !cmd.Flags().Changed("flaky-check-retry") {
				c.cfg.Test.MaxFlakyChecks = 3
			}

			// if the user passes a value for this field, store it
			if cmd.Flags().Changed("flaky-check-retry") {
				c.cfg.Test.MaxFlakyChecks, err = cmd.Flags().GetUint32("flaky-check-retry")
				if err != nil {
					errMsg := "failed to get the provided flaky-check-retry count"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}

			// if the user passes a value for this field, store it
			if cmd.Flags().Changed("max-fail-attempts") {
				c.cfg.Test.MaxFailAttempts, err = cmd.Flags().GetUint32("max-fail-attempts")
				if err != nil {
					errMsg := "failed to get the provided max-fail-attempts count"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
			}

			// don't allow zero maxFlakyChecks and if must pass mode is enabled, then maxFailAttempts can't be zero.
			if c.cfg.Test.MaxFlakyChecks == 0 {
				return fmt.Errorf("value for maxFlakyChecks cannot be zero")
			}
			if mustPass && c.cfg.Test.MaxFailAttempts == 0 {
				return fmt.Errorf("in must pass mode, value for maxFailAttempts cannot be zero")
			}

			if mustPass && !cmd.Flags().Changed("test-sets") {
				return fmt.Errorf("--test-sets flag must be set to use --must-pass=true")
			}

			// skip coverage by default if command is of type docker
			if utils.CmdType(c.cfg.CommandType) != "native" && !cmd.Flags().Changed("skip-coverage") {
				c.cfg.Test.SkipCoverage = true
			}

			if c.cfg.Test.Delay <= 5 {
				c.logger.Info(fmt.Sprintf("Delay is set to %d seconds, incase your app takes more time to start use --delay to set custom delay", c.cfg.Test.Delay))
				if c.cfg.InDocker {
					c.logger.Info(LogExample(DelayExample(utils.CmdType(c.cfg.CommandType))))
				} else {
					c.logger.Info("Example usage: " + cmd.Example)
				}
			}
		}
		globalPassthrough, err := cmd.Flags().GetBool("global-passthrough")
		if err != nil {
			errMsg := "failed to read the global passthrough flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Record.GlobalPassthrough = globalPassthrough

		// The flag, when given, wins over keploy.yml's record.disableHandshakeHold.
		if cmd.Flags().Changed("disable-handshake-hold") {
			disableHandshakeHold, err := cmd.Flags().GetBool("disable-handshake-hold")
			if err != nil {
				errMsg := "failed to read the disable-handshake-hold flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Record.DisableHandshakeHold = disableHandshakeHold
		}

		if cmd.Name() == "record" {
			opportunisticTLSIntercept, err := cmd.Flags().GetBool("opportunistic-tls-intercept")
			if err != nil {
				errMsg := "failed to read the opportunistic-tls-intercept flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Record.OpportunisticTLSIntercept = opportunisticTLSIntercept

			// Upstream TLS verification. Unlike the flat flags above these
			// must be applied ONLY when the user actually typed them.
			// record.upstreamTls is a nested block, and utils.BindFlagsToViper
			// derives its viper key from the kebab flag name
			// (upstream-tls-verify → record.upstreamTlsVerify), which does not
			// address record.upstreamTls.verify — so viper.Unmarshal cannot
			// carry the flag into the struct and this assignment is the only
			// path. Flags are registered before keploy.yml is read, so an
			// unconditional assignment would push the flag DEFAULT over a value
			// the user set in keploy.yml. Gating on Changed() keeps the
			// precedence flag > yaml > default.
			if cmd.Flags().Changed("upstream-tls-verify") {
				upstreamTLSVerify, err := cmd.Flags().GetBool("upstream-tls-verify")
				if err != nil {
					errMsg := "failed to read the upstream-tls-verify flag"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
				c.cfg.Record.UpstreamTLS.Verify = upstreamTLSVerify
			}
			if cmd.Flags().Changed("upstream-tls-ca-cert") {
				upstreamTLSCACert, err := cmd.Flags().GetString("upstream-tls-ca-cert")
				if err != nil {
					errMsg := "failed to read the upstream-tls-ca-cert flag"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
				c.cfg.Record.UpstreamTLS.CACert = upstreamTLSCACert
			}

			// Read --disable-mapping if the user explicitly passed it on
			// `keploy record`, or if keploy.yml hasn't set the field at
			// all (so we fall back to the flag's default). Matches the
			// pattern at the `test` subcommand parser. The resolved value
			// is forwarded into the spawned agent via the orchestrator's
			// --disable-mapping arg (see docker / native agent launch
			// paths in pkg/platform), so mappings.yaml production tracks
			// the operator's intent end-to-end.
			if cmd.Flags().Changed("disable-mapping") || !viper.IsSet("disableMapping") {
				disableMapping, err := cmd.Flags().GetBool("disable-mapping")
				if err != nil {
					errMsg := "failed to get the disable-mapping flag"
					utils.LogError(c.logger, err, errMsg)
					return errors.New(errMsg)
				}
				c.cfg.DisableMapping = disableMapping
			}
		}
		dropPassthroughKeys(c.logger, c.cfg, cmd.Name())
		if cmd.Name() == "test" {
			dropHealthPollTimeout(c.logger, c.cfg)
		}
		// The bypassRules are final here: keploy.yml's, the flag's ports, and
		// what the proven switch dropped.
		if err := config.CheckBypassRules(c.cfg); err != nil {
			utils.LogError(c.logger, nil, err.Error())
			return err
		}

	case "normalize":
		var err error
		if c.cfg.Path, err = c.keployFolder(c.cfg.Path); err != nil {
			return err
		}
		tests, err := cmd.Flags().GetString("tests")
		if err != nil {
			errMsg := "failed to read tests to be normalized"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		err = config.SetSelectedTestsNormalize(c.cfg, tests)
		if err != nil {
			errMsg := "failed to normalize the selected tests"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

		c.cfg.Normalize.AllowHighRisk, err = cmd.Flags().GetBool("allow-high-risk")
		if err != nil {
			errMsg := "failed to read allow-high-risk flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}

	case "templatize":
		var err error
		if c.cfg.Path, err = c.keployFolder(c.cfg.Path); err != nil {
			return err
		}
		// -t "test-set-1, test-set-2", the help text's own example, keeps the
		// space after the comma: each name is trimmed, as keploy test's are.
		c.cfg.Templatize.TestSets = config.TestSetNames(c.cfg.Templatize.TestSets)
		c.cfg.Templatize.TestSetsFromCommandLine = cmd.Flags().Changed("testsets") && len(c.cfg.Templatize.TestSets) > 0
	case "agent":
		globalPassthrough, err := cmd.Flags().GetBool("global-passthrough")
		if err != nil {
			errMsg := "failed to read the global passthrough flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.GlobalPassthrough = globalPassthrough

		allowEgress, err := cmd.Flags().GetStringSlice("allow-egress")
		if err != nil {
			errMsg := "failed to read the allow-egress flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		if c.cfg.Agent.AllowEgress, err = models.NormalizeAllowEgress(allowEgress); err != nil {
			utils.LogError(c.logger, err, "refusing --allow-egress")
			return err
		}

		disableHandshakeHold, err := cmd.Flags().GetBool("disable-handshake-hold")
		if err != nil {
			errMsg := "failed to read the disable-handshake-hold flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.DisableHandshakeHold = disableHandshakeHold

		capturePackets, err := cmd.Flags().GetBool("capture-packets")
		if err != nil {
			errMsg := "failed to read the capture-packets flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.CapturePackets = capturePackets

		opportunisticTLSIntercept, err := cmd.Flags().GetBool("opportunistic-tls-intercept")
		if err != nil {
			errMsg := "failed to read the opportunistic-tls-intercept flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.OpportunisticTLSIntercept = opportunisticTLSIntercept

		channelBindingShim, err := cmd.Flags().GetBool("channel-binding-shim")
		if err != nil {
			errMsg := "failed to read the channel-binding-shim flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.ChannelBindingShim = channelBindingShim

		mockMode, err := cmd.Flags().GetBool("mock-mode")
		if err != nil {
			errMsg := "failed to read the mock-mode flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.MockMode = mockMode

		recordRequests, err := cmd.Flags().GetBool("record-requests")
		if err != nil {
			errMsg := "failed to read the record-requests flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.RecordRequests = recordRequests

		settleReads, err := cmd.Flags().GetBool("settle-reads")
		if err != nil {
			errMsg := "failed to read the settle-reads flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.SettleReads = settleReads

		proven, err := cmd.Flags().GetBool(provenswitch.AgentFlag)
		if err != nil {
			errMsg := "failed to read the proven flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		// On or off, from the flag alone: the agent's own environment never
		// decides, so it cannot disagree with the CLI that started it.
		pinProvenSwitch(proven)
		if provenswitch.On() {
			c.logger.Debug("the proven model's staging switch is on in this agent (KEPLOY_PROVEN=1, passed as --proven)")
		}
		if v, ignored := provenswitch.IgnoredEnv(); ignored {
			c.logger.Warn("KEPLOY_PROVEN in the agent's own environment is ignored: an agent takes the proven switch only from the --proven flag of the keploy that starts it",
				zap.String("value", v), zap.Bool("proven", provenswitch.On()))
		}
		if internal, err := cmd.Flags().GetBool(telemetry.AgentFlag); err == nil && internal {
			telemetry.MarkInternal()
		}
		if host, err := cmd.Flags().GetString(containerkey.AgentFlag); err == nil && host != "" {
			setDockerHost(host)
		}
		if verify, err := cmd.Flags().GetBool(provenswitch.VerifyFlag); err == nil && verify {
			setExactViewVerify(true)
			c.logger.Info("the exact view's verify mode is on in this agent: each read it keeps is recomputed, and a difference fails the read (KEPLOY_EXACT_VIEW_VERIFY=1, passed as --exact-view-verify)")
		}

		// Upstream TLS verification, forwarded from the orchestrator. Gated on
		// Changed() — but the gate now records that the flag was PRESENT
		// (…Set) rather than leaving the agent to guess. The orchestrator
		// forwards its own already-resolved value unconditionally as
		// --upstream-tls-verify=%t (see pkg/platform/http/agent.go and
		// pkg/platform/docker), so for an orchestrator-spawned agent the flag
		// is always present and always wins over the keploy.yml the agent
		// happens to share with the CLI on a native run. Without the marker an
		// explicit `--upstream-tls-verify=false` is indistinguishable from
		// "not specified" and cannot switch a yaml `verify: true` back off —
		// which it CAN under docker, where the container never sees the file.
		// One config must not mean two things. See
		// proxy.resolveUpstreamTLSConfig for the consumer.
		if cmd.Flags().Changed("upstream-tls-verify") {
			upstreamTLSVerify, err := cmd.Flags().GetBool("upstream-tls-verify")
			if err != nil {
				errMsg := "failed to read the upstream-tls-verify flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Agent.UpstreamTLSVerify = upstreamTLSVerify
			c.cfg.Agent.UpstreamTLSVerifySet = true
		}
		if cmd.Flags().Changed("upstream-tls-ca-cert") {
			upstreamTLSCACert, err := cmd.Flags().GetString("upstream-tls-ca-cert")
			if err != nil {
				errMsg := "failed to read the upstream-tls-ca-cert flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.Agent.UpstreamTLSCACert = upstreamTLSCACert
			c.cfg.Agent.UpstreamTLSCACertSet = true
		}

		isdocker, err := cmd.Flags().GetBool("is-docker")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get is-docker flag")
			return nil
		}
		c.cfg.Agent.IsDocker = isdocker
		if isdocker && provenswitch.On() {
			// keploy's agent container has no Docker socket: it names
			// container destinations from the list its keploy CLI pushes
			// (containerkey).
			usePushedContainers()
		}

		enableTesting, err := cmd.Flags().GetBool("enable-testing")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get enable-testing flag")
			return nil
		}
		c.cfg.Agent.EnableTesting = enableTesting

		port, err := cmd.Flags().GetUint32("port")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get port flag")
			return nil
		}
		c.cfg.Agent.AgentPort = port

		clientNSPid, err := cmd.Flags().GetUint32("client-pid")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get clientPID flag")
			return nil
		}
		c.cfg.Agent.ClientNSPID = clientNSPid
		clientPIDNS, err := cmd.Flags().GetString("client-pid-ns")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get the client-pid-ns flag")
			return nil
		}
		c.cfg.Agent.ClientPIDNS = clientPIDNS
		// Said once: what reads the CLI's pid in this agent's /proc reads it
		// through utils.ClientPIDHere, and each takes it, or not, alike. A
		// docker agent runs in a pid namespace of its own, so there the CLI's
		// pid is expected to be another namespace's.
		if here := utils.ClientPIDHere(clientNSPid, clientPIDNS); here.Why != "" {
			say := c.logger.Warn
			if isdocker {
				say = c.logger.Debug
			}
			say("keploy's agent does not take the CLI's pid as said, or takes it by its number alone", zap.Uint32("clientPID", clientNSPid), zap.String("clientPIDNS", clientPIDNS), zap.Uint32("takenPID", here.PID), zap.String("why", here.Why))
		}

		caJavaHome, err := cmd.Flags().GetString("ca-java-home")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get ca-java-home flag")
			return nil
		}
		// Trim whitespace so accidental `--ca-java-home=" "` doesn't
		// short-circuit auto-detection with a junk path that will
		// stat-fail in installJavaCAForHome and fall back to PATH
		// keytool anyway (but logged at Debug as a spurious override).
		c.cfg.Agent.CAJavaHome = strings.TrimSpace(caJavaHome)

		mode, err := cmd.Flags().GetString("mode")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get mode flag")
			return nil
		}

		c.cfg.Agent.Mode = models.Mode(mode)

		proxyPort, err := cmd.Flags().GetUint32("proxy-port")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get proxyPort flag")
			return nil
		}
		c.cfg.Agent.ProxyPort = proxyPort

		incomingProxyPort, err := cmd.Flags().GetUint16("incoming-proxy-port")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get incomingProxyPort flag")
			return nil
		}
		c.cfg.Agent.IncomingProxyPort = incomingProxyPort

		dnsPort, err := cmd.Flags().GetUint32("dns-port")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get dns-port flag; verify the --dns-port value and try again")
			return fmt.Errorf("failed to get dns-port flag: %w", err)
		}
		c.cfg.Agent.DnsPort = dnsPort

		synchronous, err := cmd.Flags().GetBool("sync")
		if err != nil {
			errMsg := "failed to get the synchronous flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.Synchronous = synchronous

		// Honour --disable-mapping passed to the agent (typically by the
		// host CLI when starting the docker-compose / k8s sidecar agent).
		// Without this, the agent process inside the container falls
		// back to the embedded default of disableMapping=true and
		// silently no-ops mappings.yaml production even when the
		// operator's keploy.yml has disableMapping: false.
		if cmd.Flags().Changed("disable-mapping") {
			disableMapping, err := cmd.Flags().GetBool("disable-mapping")
			if err != nil {
				errMsg := "failed to get the disable-mapping flag"
				utils.LogError(c.logger, err, errMsg)
				return errors.New(errMsg)
			}
			c.cfg.DisableMapping = disableMapping
		}

		enableSampling, err := cmd.Flags().GetInt("enable-sampling")
		if err != nil {
			errMsg := "failed to get the enable-sampling flag"
			utils.LogError(c.logger, err, errMsg)
			return errors.New(errMsg)
		}
		c.cfg.Agent.EnableSampling = enableSampling

		buildDelay, err := cmd.Flags().GetUint64("build-delay")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get build-delay flag; verify the --build-delay value and try again")
			return fmt.Errorf("failed to get build-delay flag: %w", err)
		}
		c.cfg.Agent.BuildDelay = buildDelay

		passThroughPorts, err := cmd.Flags().GetUintSlice("pass-through-ports")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get pass-through-ports flag; verify the --pass-through-ports value and try again")
			return fmt.Errorf("failed to get pass-through-ports flag: %w", err)
		}
		c.cfg.Agent.PassThroughPorts = passThroughPorts

		if cmd.Flags().Changed("memory-limit") {
			memoryLimit, err := cmd.Flags().GetUint64("memory-limit")
			if err != nil {
				errMsg := "failed to get memory-limit flag; verify the --memory-limit value and try again"
				utils.LogError(c.logger, err, errMsg)
				return fmt.Errorf("failed to get memory-limit flag: %w", err)
			}
			c.cfg.Agent.MemoryLimit = memoryLimit
		}

		// Resolve record-buffer values forwarded via argv from the
		// orchestrator (host CLI). The agent's own keploy.yml may also
		// set these; argv wins if explicitly passed. Env vars on the
		// agent process win over argv (lets operators tune a running
		// container without rebuilding the orchestrator command).
		if err := c.resolveRecordBufferUint64(cmd, "max-memory-per-conn", "KEPLOY_RECORD_MAX_MEMORY_PER_CONN", &c.cfg.Record.RecordBuffer.MaxMemoryPerConnection); err != nil {
			return err
		}
		if err := c.resolveRecordBufferInt(cmd, "queue-size", "KEPLOY_RECORD_QUEUE_SIZE", &c.cfg.Record.RecordBuffer.QueueSize); err != nil {
			return err
		}
		if err := c.resolveRecordBufferDuration(cmd, "consumer-stall-grace", "KEPLOY_RECORD_CONSUMER_STALL_GRACE", &c.cfg.Record.RecordBuffer.ConsumerStallGrace); err != nil {
			return err
		}
		if err := c.resolveRecordBufferDuration(cmd, "half-close-grace", "KEPLOY_RECORD_HALF_CLOSE_GRACE", &c.cfg.Record.RecordBuffer.HalfCloseGrace); err != nil {
			return err
		}

		// Cross-check: max-memory-per-conn must not exceed the agent's
		// memory limit. --memory-limit (Agent.MemoryLimit in MB) is what
		// memoryguard budgets against; in a k8s injection it now carries the
		// container LIMIT (2× the request), i.e. the real OOM boundary, so
		// checking the per-connection buffer against it is the correct bound —
		// k8s-proxy validates the same limit at record-start (ApplyRecordConfig).
		// If the per-connection buffer alone exceeds the whole budget, a single
		// large response will OOM the recording loop before any concurrency.
		// Skip when MemoryLimit=0 (uncapped); proxy.go's
		// clampRecordBuffer still applies the 2 GiB upper bound there.
		if c.cfg.Agent.MemoryLimit > 0 && c.cfg.Record.RecordBuffer.MaxMemoryPerConnection > 0 {
			memBytes := c.cfg.Agent.MemoryLimit * 1024 * 1024
			if c.cfg.Record.RecordBuffer.MaxMemoryPerConnection > memBytes {
				return fmt.Errorf("Max Memory Per API Call (%d MB) cannot exceed the Keploy Agent Memory Limit (%d MB).",
					bytesToMBCeil(c.cfg.Record.RecordBuffer.MaxMemoryPerConnection),
					c.cfg.Agent.MemoryLimit)
			}
		}

		if _, err := memoryguard.LimitBytes(c.cfg.Agent.MemoryLimit); err != nil {
			utils.LogError(c.logger, err, "invalid memory limit for keploy agent; use a positive MB value within int64 range or set --memory-limit=0 to disable")
			return err
		}
		if c.cfg.Agent.MemoryLimit > 0 && !c.cfg.Agent.IsDocker {
			c.logger.Info("--memory-limit is only effective in Docker mode; ignoring",
				zap.Uint64("memory_limit_mb", c.cfg.Agent.MemoryLimit))
			c.cfg.Agent.MemoryLimit = 0
		}

	}

	return nil
}

// resolveRecordBufferUint64 applies flag→env override semantics for one
// record-buffer uint64 field. Used by ValidateFlags' record and agent
// branches which would otherwise duplicate this dance verbatim.
//
// Semantics: a Changed flag wins over the existing config value; an
// env var wins over both. Malformed env values are warned and ignored
// (the config keeps whatever the flag/yaml resolved to) — record-path
// configuration mistakes must never tear down the daemon.
func (c *CmdConfigurator) resolveRecordBufferUint64(cmd *cobra.Command, flagName, envName string, target *uint64) error {
	if cmd.Flags().Changed(flagName) {
		v, err := cmd.Flags().GetUint64(flagName)
		if err != nil {
			utils.LogError(c.logger, err, "failed to get "+flagName+" flag")
			return fmt.Errorf("failed to get %s flag: %w", flagName, err)
		}
		*target = v
	}
	if envVal := os.Getenv(envName); envVal != "" {
		v, err := strconv.ParseUint(envVal, 10, 64)
		if err != nil {
			c.logger.Debug("ignoring malformed env var; expected unsigned integer",
				zap.String("envVar", envName),
				zap.String("value", envVal),
				zap.Error(err))
		} else {
			*target = v
		}
	}
	return nil
}

// resolveRecordBufferInt is the int sibling of resolveRecordBufferUint64.
// Kept as a separate helper rather than a generic because cobra's flag
// accessors are typed and the env-parse uses strconv.Atoi here.
func (c *CmdConfigurator) resolveRecordBufferInt(cmd *cobra.Command, flagName, envName string, target *int) error {
	if cmd.Flags().Changed(flagName) {
		v, err := cmd.Flags().GetInt(flagName)
		if err != nil {
			utils.LogError(c.logger, err, "failed to get "+flagName+" flag")
			return fmt.Errorf("failed to get %s flag: %w", flagName, err)
		}
		*target = v
	}
	if envVal := os.Getenv(envName); envVal != "" {
		v, err := strconv.Atoi(envVal)
		if err != nil {
			c.logger.Debug("ignoring malformed env var; expected integer",
				zap.String("envVar", envName),
				zap.String("value", envVal),
				zap.Error(err))
		} else {
			*target = v
		}
	}
	return nil
}

// resolveRecordBufferDuration is the time.Duration sibling of
// resolveRecordBufferUint64. Same precedence (flag, then env) and the same
// tolerance for a malformed env var: log at debug and keep the previous
// value rather than failing the command, because a typo'd tuning knob must
// not stop a recording. The env value accepts any time.ParseDuration form
// ("2s", "500ms", "1m30s"); a bare integer is rejected as malformed rather
// than guessed at, since the unit is exactly the thing worth being explicit
// about.
func (c *CmdConfigurator) resolveRecordBufferDuration(cmd *cobra.Command, flagName, envName string, target *time.Duration) error {
	if cmd.Flags().Changed(flagName) {
		v, err := cmd.Flags().GetDuration(flagName)
		if err != nil {
			utils.LogError(c.logger, err, "failed to get "+flagName+" flag")
			return fmt.Errorf("failed to get %s flag: %w", flagName, err)
		}
		*target = v
	}
	if envVal := os.Getenv(envName); envVal != "" {
		v, err := time.ParseDuration(envVal)
		if err != nil {
			c.logger.Debug("ignoring malformed env var; expected a duration such as \"2s\"",
				zap.String("envVar", envName),
				zap.String("value", envVal),
				zap.Error(err))
		} else {
			*target = v
		}
	}
	return nil
}

// bytesToMBCeil converts bytes to MiB with ceiling rounding so the
// formatted error never under-reports the configured value (e.g.,
// 1.5 MiB worth of bytes prints as "2 MB", not "1 MB"). Float
// formatting was tempting but a trailing ".00" looks awkward in the
// majority case where users enter whole-MB values; ceil-int strikes
// the right balance.
func bytesToMBCeil(b uint64) uint64 {
	const mib = uint64(1024 * 1024)
	return (b + mib - 1) / mib
}

func (c *CmdConfigurator) CreateConfigFile(ctx context.Context, defaultCfg config.Config) error {
	defaultCfg = c.UpdateConfigData(defaultCfg)
	configData := defaultCfg
	configDataBytes, err := yaml.Marshal(configData)
	if err != nil {
		utils.LogError(c.logger, err, "failed to marshal config data")
		return errors.New("failed to marshal config data")
	}

	// Ensure the config directory exists before creating the file
	if err := os.MkdirAll(c.cfg.ConfigPath, os.ModePerm); err != nil {
		errMsg := fmt.Sprintf("failed to create config directory: %v", err)
		utils.LogError(c.logger, err, errMsg)
		return errors.New(errMsg)
	}

	configFilePath := filepath.Join(c.cfg.ConfigPath, "keploy.yml")
	// "based on the flags that are used" -- so the file holds the flags that
	// were used, not the defaults that were not.
	if err := tools.WriteMinimalConfig(c.logger, configFilePath, string(configDataBytes)); err != nil {
		// Wrapped, not replaced: a caller that cannot see EACCES or ENOSPC
		// cannot tell the user which of them it was, and this used to throw
		// the cause away AND stop logging it.
		return fmt.Errorf("failed to create config file at %s: %w", configFilePath, err)
	}
	c.logger.Info("Generated config file based on the flags that are used")
	return nil
}

func (c *CmdConfigurator) UpdateConfigData(defaultCfg config.Config) config.Config {
	defaultCfg.Command = c.cfg.Command
	defaultCfg.Test.Delay = c.cfg.Test.Delay
	defaultCfg.AppName = c.cfg.AppName
	defaultCfg.Test.APITimeout = c.cfg.Test.APITimeout
	defaultCfg.ContainerName = c.cfg.ContainerName
	defaultCfg.Test.IgnoreOrdering = c.cfg.Test.IgnoreOrdering
	defaultCfg.Test.Language = c.cfg.Test.Language
	defaultCfg.DisableANSI = c.cfg.DisableANSI
	defaultCfg.Test.SkipCoverage = c.cfg.Test.SkipCoverage
	defaultCfg.Test.Mocking = c.cfg.Test.Mocking
	defaultCfg.Test.DisableLineCoverage = c.cfg.Test.DisableLineCoverage
	defaultCfg.StorageFormat = c.cfg.StorageFormat
	return defaultCfg
}

// addMockFlags registers the flags for `keploy mock record` and
// `keploy mock replay`. The set is intentionally small: two verbs, --name,
// --on-miss, plus the command/path/docker knobs record and test already use.
func (c *CmdConfigurator) addMockFlags(cmd *cobra.Command) error {
	cmd.Flags().StringP("command", "c", c.cfg.Command, "Command that runs your test suite, e.g. \"pytest\" or \"go test ./...\"")
	cmd.Flags().StringP("path", "p", ".", "Path to the local directory where the mock set is stored (keploy/<name>/)")
	cmd.Flags().String("name", c.cfg.Mock.Name, "Name of the mock set to record into / replay from (default \"default\")")
	cmd.Flags().String("cmd-type", c.cfg.CommandType, "Type of command (native/docker-run/docker-start/docker-compose/from-container)")
	cmd.Flags().String("container-name", c.cfg.ContainerName, "Name of the application's docker container (docker/compose runs)")
	cmd.Flags().String("from-container", c.cfg.FromContainer, "Record against an already-running container: keploy re-creates it under its own namespaces. Replaces -c")
	cmd.Flags().StringP("network-name", "n", c.cfg.NetworkName, "Name of the application's docker network")
	cmd.Flags().Uint64P("build-delay", "b", c.cfg.BuildDelay, "Time to wait for a docker container to build")
	cmd.Flags().Uint32("proxy-port", c.cfg.ProxyPort, "Port used by the Keploy proxy to intercept outgoing calls")
	cmd.Flags().Uint32("dns-port", c.cfg.DNSPort, "Port used by the Keploy DNS server")
	cmd.Flags().UintSlice("pass-through-ports", config.GetByPassPorts(c.cfg), "Destination ports to leave untouched (never mocked)")
	cmd.Flags().Bool("local", c.cfg.Mock.Local, "Use the local file-backed mock store even when a cloud registry is configured")
	cmd.Flags().Bool("disable-handshake-hold", false, "Accept every outgoing connection at once instead of holding its handshake until the real destination answers")

	switch cmd.Name() {
	case "record":
		cmd.Flags().Duration("record-timer", c.cfg.Mock.RecordTimer, "Optional upper bound on the record session (e.g. \"30s\"); the runner exiting ends it first")
		cmd.Flags().Bool("record-requests", c.cfg.Mock.RecordRequests, "Record the app's incoming requests and responses as test cases (on by default; --record-requests=false turns it off); pass the app's port with --pass-through-ports so the tests reach it")
		cmd.Flags().Bool("ignore-static-assets", c.cfg.Record.IgnoreStaticAssets, "Skip recording successful GET/HEAD web static asset responses (CSS, JS, fonts, images, audio, video) as test cases when --record-requests is enabled")
	case "replay":
		cmd.Flags().String("on-miss", c.cfg.Mock.OnMiss, "What to do when an outgoing call matches no recorded mock: fail | passthrough | record")
		cmd.Flags().Bool("strict", c.cfg.Mock.Strict, "Exit non-zero if a call missed its recorded mock (dependency contract drift); a DNS lookup or a connection that sent nothing does not count")
		cmd.Flags().Bool("emit-mock-events", c.cfg.Mock.EmitMockEvents, "Log one line per mock as it is first served (stdout; stderr under --json)")
		cmd.Flags().Uint64P("delay", "d", 0, "Seconds to wait for the runner to be ready before it starts issuing calls")
		cmd.Flags().Float64("min-coverage", c.cfg.Mock.MinCoverage, "Fail the replay when the test run covers less than this percentage of the code, from the coverage report the test command writes (0 disables)")
		cmd.Flags().String("coverage-report", c.cfg.Mock.CoverageReport, "Coverage report the test command writes, when it is not a default location (coverage.out, coverage/lcov.info, coverage.xml, jacoco.xml, ...)")
		cmd.Flags().StringArray("run-only", c.cfg.Mock.RunOnly, "Run only this test (repeat the flag for more; the name as the test runner's harness reports it, and a subtest runs with its test); the harness skips the rest")
		cmd.Flags().StringSlice("allow-egress", c.cfg.Test.AllowEgress, "What the replay may reach on the real network (repeat or comma-separated), the same list as keploy test's test.allowEgress. \"dns\" forwards a DNS query no mock answers to the host's and public resolvers too; without it a miss is forwarded only to a resolver inside the replay's own network (docker's, the container network's or the cluster's)")
	}
	return nil
}

// readMockAllowEgress resolves `keploy mock replay`'s opt-in to real egress.
// It is keploy test's list, not a mock.* one: keploy.yml's test.allowEgress
// opens the same egress for both replays, and --allow-egress replaces it for
// this run. An entry keploy does not act on stops the run before anything
// starts, as it does for keploy test.
func (c *CmdConfigurator) readMockAllowEgress(cmd *cobra.Command) error {
	entries := c.cfg.Test.AllowEgress
	if cmd.Flags().Changed("allow-egress") {
		flagEntries, err := cmd.Flags().GetStringSlice("allow-egress")
		if err != nil {
			utils.LogError(c.logger, err, "failed to read the allow-egress flag")
			return errors.New("failed to read the allow-egress flag")
		}
		entries = flagEntries
	}
	allowEgress, err := models.NormalizeAllowEgress(entries)
	if err != nil {
		utils.LogError(c.logger, err, "refusing test.allowEgress")
		return err
	}
	c.cfg.Test.AllowEgress = allowEgress
	return nil
}

// readMockBool copies a bool flag into dst unless keploy.yml set the key and the flag was left alone.
func (c *CmdConfigurator) readMockBool(cmd *cobra.Command, flag, key string, dst *bool) error {
	if !cmd.Flags().Changed(flag) && viper.IsSet(key) {
		return nil
	}
	v, err := cmd.Flags().GetBool(flag)
	if err != nil {
		utils.LogError(c.logger, err, "failed to get the "+flag+" flag")
		return fmt.Errorf("failed to get the %s flag", flag)
	}
	*dst = v
	return nil
}

// readMockSetName resolves --name (default "default") and refuses a name that
// is not one directory. The set is keploy/<name>/: "team/payments" nested it
// where keploy/.gitignore's /*/ entries do not reach -- committing a local
// replay receipt, test command and all -- and "../x" put it outside keploy/.
func (c *CmdConfigurator) readMockSetName(cmd *cobra.Command) error {
	name, err := cmd.Flags().GetString("name")
	if err != nil {
		utils.LogError(c.logger, err, "failed to get the name flag")
		return errors.New("failed to get the name flag")
	}
	if cmd.Flags().Changed("name") {
		c.cfg.Mock.Name = name
	}
	if c.cfg.Mock.Name == "" {
		c.cfg.Mock.Name = "default"
	}
	if err := pathsafe.ValidateSingleSegment(c.cfg.Mock.Name, false); err != nil {
		return fmt.Errorf("invalid mock set --name: %w", err)
	}
	return nil
}

// readMockCoverageFlags resolves --min-coverage and --coverage-report against
// keploy.yml's mock.minCoverage and mock.coverageReport.
//
// Both are guarded like emit-mock-events: the flag defaults were captured from
// a zero config before viper read keploy.yml, so an unguarded read would
// replace a committed `mock.minCoverage: 80` with 0 and silently switch the
// team's gate off. An explicit flag still wins over the file.
func (c *CmdConfigurator) readMockCoverageFlags(cmd *cobra.Command) error {
	if cmd.Flags().Changed("min-coverage") || !viper.IsSet("mock.minCoverage") {
		minCov, err := cmd.Flags().GetFloat64("min-coverage")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get the min-coverage flag")
			return errors.New("failed to get the min-coverage flag")
		}
		c.cfg.Mock.MinCoverage = minCov
	}
	// NaN passes both range checks, and every comparison with it is false:
	// a floor of NaN would never fail anything.
	if v := c.cfg.Mock.MinCoverage; math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
		return fmt.Errorf("invalid --min-coverage %v: it is a percentage, from 0 (off) to 100", c.cfg.Mock.MinCoverage)
	}
	if v := c.cfg.Mock.MinCoverage; v > 0 && v < 1 {
		// JaCoCo and Cobertura write coverage as a ratio (0.8 for 80%).
		c.logger.Warn("--min-coverage is a percentage: this floor is under 1%",
			zap.Float64("min-coverage", v),
			zap.String("next_step", fmt.Sprintf("for %v%% write %v", v*100, v*100)))
	}
	if cmd.Flags().Changed("coverage-report") || !viper.IsSet("mock.coverageReport") {
		covReport, err := cmd.Flags().GetString("coverage-report")
		if err != nil {
			utils.LogError(c.logger, err, "failed to get the coverage-report flag")
			return errors.New("failed to get the coverage-report flag")
		}
		c.cfg.Mock.CoverageReport = covReport
	}
	return nil
}

// readMockRunOnly resolves --run-only against keploy.yml's mock.runOnly,
// guarded like the coverage flags so an untouched flag does not erase a
// committed list.
func (c *CmdConfigurator) readMockRunOnly(cmd *cobra.Command) error {
	if !cmd.Flags().Changed("run-only") && viper.IsSet("mock.runOnly") {
		return nil
	}
	runOnly, err := cmd.Flags().GetStringArray("run-only")
	if err != nil {
		utils.LogError(c.logger, err, "failed to get the run-only flag")
		return errors.New("failed to get the run-only flag")
	}
	c.cfg.Mock.RunOnly = runOnly
	return nil
}

// validateMockFlags resolves and validates flags for the mock record/replay
// subcommands. It mirrors the record/test path (command type, platform gate,
// keploy folder resolution + permissions) but reads the mock-specific flags.
func (c *CmdConfigurator) validateMockFlags(ctx context.Context, cmd *cobra.Command) error {
	// Before the command type, as in validateFlags. --from-container without
	// -c sets a configured command aside below: nothing runs it.
	runs := c.cfg.Command
	if cmd.Flags().Changed("from-container") && !cmd.Flags().Changed("command") {
		runs = ""
	}
	if err := refuseEngineCommand(cmd, runs); err != nil {
		return err
	}

	// Resolve the command type (native vs docker-*).
	commandType, err := resolveCommandType(c.logger, cmd, c.cfg.Command, c.cfg.CommandType)
	if err != nil {
		return err
	}
	c.cfg.CommandType = commandType
	// --from-container IS the command type. Nothing can detect it: detection
	// reads the command string, and this mode has none. Refuse a contradicting
	// --cmd-type rather than silently picking one, because the two disagree
	// about something as load-bearing as whether a shell runs at all.
	// Only the FLAG implies the kind, never a config-file value. The privilege
	// decision is taken from raw argv before cobra parses anything
	// (ShouldReexecWithSudo), so a fromContainer that exists only in keploy.yml
	// would start the run unprivileged and die writing perf_event_paranoid -
	// the same trap documented for cmdType above. Refusing it is the honest
	// answer; silently honouring it is how that bug was shipped the first time.
	if c.cfg.FromContainer != "" && !cmd.Flags().Changed("from-container") {
		return fmt.Errorf("fromContainer in the config file is not honoured; pass --from-container on the command line instead")
	}
	if c.cfg.FromContainer != "" {
		if cmd.Flags().Changed("cmd-type") && utils.CmdType(c.cfg.CommandType) != utils.FromContainer {
			return fmt.Errorf("--from-container implies --cmd-type %s, but %q was given", utils.FromContainer, c.cfg.CommandType)
		}
		c.cfg.CommandType = string(utils.FromContainer)
	} else if utils.CmdType(c.cfg.CommandType) == utils.FromContainer {
		return fmt.Errorf("--cmd-type %s needs --from-container to name the container to record against", utils.FromContainer)
	}
	// Ask the same extension point `record`/`test` use (see the identical check
	// above in validateFlags). This literal was copied here from the record path
	// as it stood BEFORE that check became nativeCommandSupportedHere(), so it
	// never learned about the native backends a wrapping build registers —
	// macOS (DYLD shim) and Windows. The result was that `keploy record` ran
	// natively on darwin while `keploy mock` refused, on the same binary.
	if (c.cfg.CommandType == string(utils.Native) || c.cfg.CommandType == string(utils.Empty)) && !nativeCommandSupportedHere() {
		// Retrying cannot help — the command shape has to change — so give the
		// caller a code that says so rather than a generic 1.
		utils.SetExitCodeOnce(utils.ExitUnsupportedPlatform)
		return fmt.Errorf("a native command is not supported on OS %s/%s for `keploy mock`; run your tests through a docker command instead (e.g. -c \"docker compose run tests\")", runtime.GOOS, runtime.GOARCH)
	}

	// Resolve the keploy folder path.
	path, err := cmd.Flags().GetString("path")
	if err != nil {
		utils.LogError(c.logger, err, "failed to get the path")
		return errors.New("failed to get the path")
	}
	if c.cfg.Path, err = c.keployFolder(path); err != nil {
		return err
	}

	// Fix folder permissions (and cache sudo creds) for native runs.
	if !utils.IsDockerCmd(utils.CmdType(c.cfg.CommandType)) {
		if err := utils.EnsureKeployFolderPermissions(cmd.Context(), c.logger, c.cfg.Path); err != nil {
			utils.LogError(c.logger, err, "failed to ensure keploy folder permissions")
			return err
		}
	}

	// -c and --from-container are alternatives: one names a command to run, the
	// other an already-running container to re-create. Exactly one is required,
	// and accepting both would leave it ambiguous which one actually ran.
	// Decided on what the USER passed, not on the resolved config: `keploy
	// record` writes the command back into keploy.yml, so in any project that
	// has recorded once viper has already populated cfg.Command - and reading
	// that as "you passed -c" would make --from-container permanently
	// unusable there, with an error about two flags the user only passed one of.
	passedCommand := cmd.Flags().Changed("command")
	passedFromContainer := cmd.Flags().Changed("from-container")
	if passedFromContainer && !passedCommand {
		// The flag wins over a stale command in the config file.
		c.cfg.Command = ""
	}
	switch {
	case passedCommand && passedFromContainer:
		utils.LogError(c.logger, nil, "both -c and --from-container were given")
		return errors.New("-c and --from-container are alternatives: pass one, not both")
	case c.cfg.Command == "" && c.cfg.FromContainer == "":
		utils.LogError(c.logger, nil, "missing required -c flag or command in config file")
		c.logger.Info(`Example usage: keploy mock record -c "pytest"`)
		c.logger.Info(`          or: keploy mock record --from-container my-app`)
		return errors.New("either a command (-c) or --from-container is required for keploy mock")
	}

	// Pass-through ports.
	bypassPorts, err := cmd.Flags().GetUintSlice("pass-through-ports")
	if err != nil {
		utils.LogError(c.logger, err, "failed to read pass-through-ports")
		return errors.New("failed to read pass-through-ports")
	}
	if provenswitch.On() {
		// keploy.yml's settings that made calls live go, mock.real replacing
		// them (U18); the command's own --pass-through-ports, which keeps
		// the app's ingress port off the proxy until the ingress row (PR 4),
		// is kept.
		dropPassthroughKeys(c.logger, c.cfg, "mock")
		if cmd.Flags().Changed("pass-through-ports") {
			config.SetByPassPorts(c.cfg, bypassPorts)
		}
	} else {
		config.SetByPassPorts(c.cfg, bypassPorts)
	}
	if err := config.CheckBypassRules(c.cfg); err != nil {
		utils.LogError(c.logger, nil, err.Error())
		return err
	}

	// Mock-set name.
	if err := c.readMockSetName(cmd); err != nil {
		return err
	}

	// --local, --strict and --on-miss are not read from their flags here:
	// PreProcessFlags' viper.Unmarshal has already put the flag, when given
	// (--local=false and --strict=false too), over the environment, over
	// keploy.yml's mock.local, mock.strict and mock.onMiss, and over the
	// flag's default. Reading a flag here again replaced keploy.yml's value
	// with that default, captured from a zero config before keploy.yml was
	// read: a committed `mock.local: true` still went to the registry, and a
	// committed `mock.strict: true` never made a replay strict.

	// The flag, when given, wins over keploy.yml's record.disableHandshakeHold.
	if cmd.Flags().Changed("disable-handshake-hold") {
		disableHandshakeHold, err := cmd.Flags().GetBool("disable-handshake-hold")
		if err != nil {
			utils.LogError(c.logger, err, "failed to read the disable-handshake-hold flag")
			return errors.New("failed to read the disable-handshake-hold flag")
		}
		c.cfg.Record.DisableHandshakeHold = disableHandshakeHold
	}

	switch cmd.Name() {
	case "record":
		if cmd.Flags().Changed("record-timer") {
			d, err := cmd.Flags().GetDuration("record-timer")
			if err != nil {
				utils.LogError(c.logger, err, "failed to get the record-timer flag")
				return errors.New("failed to get the record-timer flag")
			}
			c.cfg.Mock.RecordTimer = d
		}
		if err := c.readMockBool(cmd, "record-requests", "mock.recordRequests", &c.cfg.Mock.RecordRequests); err != nil {
			return err
		}
		if err := c.readMockBool(cmd, "ignore-static-assets", "record.ignoreStaticAssets", &c.cfg.Record.IgnoreStaticAssets); err != nil {
			return err
		}
	case "replay":
		// The miss policy as resolved above, from --on-miss or mock.onMiss.
		onMiss := strings.ToLower(strings.TrimSpace(c.cfg.Mock.OnMiss))
		if onMiss == "" {
			onMiss = string(models.MissFail)
		}
		if !models.MissPolicy(onMiss).Valid() {
			return fmt.Errorf("invalid on-miss value %q (--on-miss, or mock.onMiss in keploy.yml): allowed values are fail, passthrough, record", onMiss)
		}
		c.cfg.Mock.OnMiss = onMiss

		// Guarded on Changed||!IsSet for the reason spelled out for
		// schema-noise-detection above: AddFlags captured this flag's default
		// from a ZERO config, and viper fills c.cfg from keploy.yml only
		// afterwards, so an unguarded read would overwrite
		// `mock.emitMockEvents: true` in keploy.yml with a stale false.
		if cmd.Flags().Changed("emit-mock-events") || !viper.IsSet("mock.emitMockEvents") {
			emitMockEvents, err := cmd.Flags().GetBool("emit-mock-events")
			if err != nil {
				utils.LogError(c.logger, err, "failed to get the emit-mock-events flag")
				return errors.New("failed to get the emit-mock-events flag")
			}
			c.cfg.Mock.EmitMockEvents = emitMockEvents
		}

		if cmd.Flags().Changed("delay") {
			d, err := cmd.Flags().GetUint64("delay")
			if err != nil {
				utils.LogError(c.logger, err, "failed to get the delay flag")
				return errors.New("failed to get the delay flag")
			}
			c.cfg.Test.Delay = d
		}

		if err := c.readMockCoverageFlags(cmd); err != nil {
			return err
		}
		if err := c.readMockRunOnly(cmd); err != nil {
			return err
		}
		if err := c.readMockAllowEgress(cmd); err != nil {
			return err
		}
	}

	return nil
}

// GeneratedAPITimeoutDefault is the apiTimeout keploy wrote into every
// keploy.yml it generated before v3.6.62, when it wrote the whole default
// config.
const GeneratedAPITimeoutDefault = 5

// generatedAPITimeout reports whether keploy.yml's test.apiTimeout is the
// default an older keploy wrote into it, not a bound the user chose (row W1,
// the coordinator's ruling): the value is GeneratedAPITimeoutDefault, and the
// keploy.yml that holds it starts with keploy's "# Generated by Keploy"
// header. Any other value, or a file without the header, is the user's.
// Under the proven switch it says so once, and how to keep a bound.
func (c *CmdConfigurator) generatedAPITimeout() bool {
	if viper.GetUint64("test.apiTimeout") != GeneratedAPITimeoutDefault {
		return false
	}
	file, ok := GeneratedDefault(c.cfg.ConfigPath, "test.apiTimeout", GeneratedAPITimeoutDefault)
	if !ok {
		return false
	}
	if provenswitch.On() {
		c.logger.Info(fmt.Sprintf("keploy.yml's test.apiTimeout: %d is the default an older keploy wrote into it, not a bound you chose, so keploy test waits for your app's answer to each test however long it takes. "+
			"To keep a bound, pass --api-timeout, or remove the \"# Generated by Keploy\" line from %s.", GeneratedAPITimeoutDefault, file))
	}
	return true
}

// GeneratedDefault reports whether the keploy.yml in configPath sets key to
// value, the default an older keploy wrote into every keploy.yml it generated,
// and so not a setting the user chose (row W1): the file starts with keploy's
// "# Generated by Keploy" header, and holds the value itself (not an override
// file). It returns the file. keploy's enterprise build reads its own
// defaults so (record.autoReplay.apiTimeout).
func GeneratedDefault(configPath, key string, value uint64) (string, bool) {
	file := loader.Find(configPath)
	if file == "" || !startsWithGeneratedHeader(file) {
		return "", false
	}
	own := viper.New()
	own.SetConfigType("yml")
	if loader.Read(own, file) != nil || !own.InConfig(key) || own.GetUint64(key) != value {
		// The value came from elsewhere (the override file): the user's.
		return "", false
	}
	return file, true
}

// startsWithGeneratedHeader reports whether file's first line is keploy's
// generated-config header (utils.GetVersionAsComment).
func startsWithGeneratedHeader(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	line, _ := bufio.NewReader(io.LimitReader(f, 256)).ReadString('\n')
	// An editor may have put a byte-order mark before it.
	line = strings.TrimPrefix(line, "\xef\xbb\xbf")
	return strings.HasPrefix(line, "# Generated by Keploy")
}

// isKeployRecord reports whether cmd is keploy record, not another command's
// record subcommand (keploy mock record).
func isKeployRecord(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Name() != "record" {
		return false
	}
	p := cmd.Parent()
	return p == nil || p.Parent() == nil
}
