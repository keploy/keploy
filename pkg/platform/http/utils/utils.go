package utils

import (
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	keployUtils "go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func splitDockerRunOptions(cmd string) (opts, tail string) {
	if end := keployUtils.DockerRunOptionsEnd(cmd); end >= 0 {
		return cmd[:end], cmd[end:]
	}
	return cmd, ""
}

func ExtractDockerFlags(cmd string) (cleanedCmd string, ports []string, networks []string) {
	opts, tail := splitDockerRunOptions(cmd)

	// 1. Extract port mapping arguments
	portRegex := regexp.MustCompile(`\s+(-p|--publish)\s+[^\s]+`)
	portArgs := portRegex.FindAllString(opts, -1)
	for _, p := range portArgs {
		ports = append(ports, strings.TrimSpace(p))
	}
	// Remove port arguments from the command
	opts = portRegex.ReplaceAllString(opts, "")

	// 2. Extract network names
	networkRegex := regexp.MustCompile(`(--network|--net)\s+([^\s]+)`)
	networkMatches := networkRegex.FindAllStringSubmatch(opts, -1)
	if len(networkMatches) > 0 {
		for _, match := range networkMatches {
			// The network name is in the second capturing group (index 2)
			if len(match) > 2 {
				networks = append(networks, match[2])
			}
		}
		// Remove network arguments from the command
		opts = networkRegex.ReplaceAllString(opts, "")
	}

	cleanedCmd = opts + tail
	return
}

// addHostRegex matches a `docker run` host entry flag, --add-host NAME:IP or
// --add-host=NAME:IP, its entry quoted or not.
var addHostRegex = regexp.MustCompile(`\s+--add-host(?:=|\s+)("[^"]*"|'[^']*'|[^\s]+)`)

// ExtractAddHosts takes the app's host entries (--add-host) out of its
// `docker run` command: under keploy the app joins the agent container's
// network namespace, where Docker refuses entries of the app's own, so the
// agent container carries them (models.SetupOptions.AppExtraHosts).
func ExtractAddHosts(cmd string) (cleanedCmd string, hosts []string) {
	opts, tail := splitDockerRunOptions(cmd)
	for _, m := range addHostRegex.FindAllStringSubmatch(opts, -1) {
		hosts = append(hosts, strings.Trim(m[1], `"'`))
	}
	return addHostRegex.ReplaceAllString(opts, "") + tail, hosts
}

// dnsFlagRegex matches a `docker run` resolver flag, --dns, --dns-search,
// --dns-option or its older spelling --dns-opt, with its value after a space
// or an =, quoted or not.
var dnsFlagRegex = regexp.MustCompile(`\s+--(dns|dns-search|dns-option|dns-opt)(?:=|\s+)("[^"]*"|'[^']*'|[^\s]+)`)

// ExtractDNSFlags takes the app's resolver settings (--dns, --dns-search,
// --dns-option) out of its `docker run` command: under keploy the app joins
// the agent container's network namespace, where Docker refuses DNS servers
// of the app's own ("conflicting options: dns and the network mode") and
// ignores its search list and options, as the app shares the agent
// container's /etc/resolv.conf. So the agent container carries them
// (models.SetupOptions.AppDNS).
func ExtractDNSFlags(cmd string) (cleanedCmd string, dns models.AppDNS) {
	opts, tail := splitDockerRunOptions(cmd)
	for _, m := range dnsFlagRegex.FindAllStringSubmatch(opts, -1) {
		v := strings.Trim(m[2], `"'`)
		switch m[1] {
		case "dns":
			dns.Servers = append(dns.Servers, v)
		case "dns-search":
			dns.Search = append(dns.Search, v)
		default:
			dns.Options = append(dns.Options, v)
		}
	}
	return dnsFlagRegex.ReplaceAllString(opts, "") + tail, dns
}

// GenerateRandomContainerName names a run's agent container. The 8 random
// bytes keep two runs on one host from drawing the same name: with 2, one in
// 65536 did, and a compose run force-removes any container of its agent's
// name before its `up` (ensureContainerNameFreeWithin), which took the other
// run's live agent. The run's CA volume is named from it too (TLSVolumeFor).
func GenerateRandomContainerName(logger *zap.Logger, prefix string) string {
	randomBytes := make([]byte, 8)
	if _, err := rand.Read(randomBytes); err != nil {
		logger.Fatal("Failed to generate random part for container name", zap.Error(err))
	}

	uuidSuffix := hex.EncodeToString(randomBytes)
	return prefix + uuidSuffix
}
