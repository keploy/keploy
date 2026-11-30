package utils

import (
	"crypto/rand"
	"encoding/hex"

	"go.keploy.io/server/v3/pkg/models"
	keployUtils "go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func ExtractDockerFlags(cmd string) (cleanedCmd string, ports []string, networks []string) {
	cleanedCmd = keployUtils.ExtractDockerRunOptions(cmd, func(flag, val string) bool {
		if val == "" {
			return false
		}
		switch flag {
		case "-p", "--publish":
			ports = append(ports, "-p "+val)
			return true
		case "--network", "--net":
			networks = append(networks, val)
			return true
		default:
			return false
		}
	})
	return cleanedCmd, ports, networks
}

// ExtractAddHosts takes the app's host entries (--add-host) out of its
// `docker run` command: under keploy the app joins the agent container's
// network namespace, where Docker refuses entries of the app's own, so the
// agent container carries them (models.SetupOptions.AppExtraHosts).
func ExtractAddHosts(cmd string) (cleanedCmd string, hosts []string) {
	cleanedCmd = keployUtils.ExtractDockerRunOptions(cmd, func(flag, val string) bool {
		if val == "" {
			return false
		}
		if flag == "--add-host" {
			hosts = append(hosts, val)
			return true
		}
		return false
	})
	return cleanedCmd, hosts
}

// ExtractDNSFlags takes the app's resolver settings (--dns, --dns-search,
// --dns-option) out of its `docker run` command: under keploy the app joins
// the agent container's network namespace, where Docker refuses DNS servers
// of the app's own ("conflicting options: dns and the network mode") and
// ignores its search list and options, as the app shares the agent
// container's /etc/resolv.conf. So the agent container carries them
// (models.SetupOptions.AppDNS).
func ExtractDNSFlags(cmd string) (cleanedCmd string, dns models.AppDNS) {
	cleanedCmd = keployUtils.ExtractDockerRunOptions(cmd, func(flag, val string) bool {
		if val == "" {
			return false
		}
		switch flag {
		case "--dns":
			dns.Servers = append(dns.Servers, val)
			return true
		case "--dns-search":
			dns.Search = append(dns.Search, val)
			return true
		case "--dns-option", "--dns-opt":
			dns.Options = append(dns.Options, val)
			return true
		default:
			return false
		}
	})
	return cleanedCmd, dns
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
