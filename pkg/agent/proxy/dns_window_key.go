package proxy

import (
	"strings"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.DNS, extractDNSWindowKeys)
}

func extractDNSWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.DNSReq == nil || m.Spec.DNSReq.Name == "" {
		return nil, true, 0
	}
	fqdn := strings.ToLower(dns.Fqdn(m.Spec.DNSReq.Name))
	return []string{"dns\x00" + fqdn}, false, 0
}
