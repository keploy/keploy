package proxy

import (
	"strconv"
	"strings"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.DNS, extractDNSWindowKeys)
	integrations.RegisterWindowStreamingKind(models.DNS)
}

func extractDNSWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.DNSReq == nil || m.Spec.DNSReq.Name == "" {
		return nil, true, 0
	}
	fqdn := strings.ToLower(dns.Fqdn(m.Spec.DNSReq.Name))
	if m.Spec.DNSReq.Qtype != 0 {
		return []string{
			"dns\x00" + fqdn,
			"dns\x00" + fqdn + ":" + strconv.Itoa(int(m.Spec.DNSReq.Qtype)),
		}, false, 0
	}
	return []string{"dns\x00" + fqdn}, false, 0
}
