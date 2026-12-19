package utils

import (
	"net/netip"
	"strings"
)

var (
	cloudMetadataIMDSV4     = netip.MustParseAddr("169.254.169.254")
	cloudMetadataECSTaskV4  = netip.MustParseAddr("169.254.170.2")
	cloudMetadataEKSPodIDV4 = netip.MustParseAddr("169.254.170.23")
	cloudMetadataAWSEC2V6   = netip.MustParseAddr("fd00:ec2::254")
	cloudMetadataEKSPodIDV6 = netip.MustParseAddr("fd00:ec2::23")
	cloudMetadataGCEV6      = netip.MustParseAddr("fd20:ce::254")
	cloudMetadataAlibabaV4  = netip.MustParseAddr("100.100.100.200")
)

// IsCloudMetadataEndpoint reports whether hostOrAddr targets a well-known cloud
// instance or workload metadata endpoint (169.254.169.254, 169.254.170.2,
// 169.254.170.23, fd00:ec2::254, fd00:ec2::23, fd20:ce::254, 100.100.100.200,
// metadata.google.internal, metadata.goog). Non-metadata link-local services
// such as AWS VPC Lattice (169.254.171.0/24, fd00:ec2:80::/64) and rootless
// Podman host.containers.internal (169.254.1.2) return false.
//
// Accepts bare hostnames, IPv4/IPv6 addresses, host:port, [ipv6]:port,
// IPv4-mapped IPv6 addresses, or full URLs, without allocating on the hot
// replay path.
func IsCloudMetadataEndpoint(hostOrAddr string) bool {
	s := strings.TrimSpace(hostOrAddr)
	if s == "" {
		return false
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		s = s[idx+3:]
		if cut := strings.IndexAny(s, "/?#"); cut >= 0 {
			s = s[:cut]
		}
		if at := strings.LastIndexByte(s, '@'); at >= 0 {
			s = s[at+1:]
		}
	} else if idx := strings.IndexAny(s, "/?#"); idx >= 0 {
		s = s[:idx]
	}
	if strings.HasPrefix(s, "[") {
		if closeIdx := strings.IndexByte(s, ']'); closeIdx > 0 {
			s = s[1:closeIdx]
		}
	} else if colon := strings.IndexByte(s, ':'); colon >= 0 && strings.LastIndexByte(s, ':') == colon {
		s = s[:colon]
	}
	host := strings.TrimSuffix(strings.TrimSpace(s), ".")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "metadata.google.internal") || strings.EqualFold(host, "metadata.goog") {
		return true
	}
	if pct := strings.IndexByte(host, '%'); pct >= 0 {
		host = host[:pct]
	}
	if host == "100.100.100.200" {
		return true
	}
	if !strings.HasPrefix(host, "169.254.") && strings.IndexByte(host, ':') < 0 {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	switch ip {
	case cloudMetadataIMDSV4,
		cloudMetadataECSTaskV4,
		cloudMetadataEKSPodIDV4,
		cloudMetadataAWSEC2V6,
		cloudMetadataEKSPodIDV6,
		cloudMetadataGCEV6,
		cloudMetadataAlibabaV4:
		return true
	default:
		return false
	}
}
