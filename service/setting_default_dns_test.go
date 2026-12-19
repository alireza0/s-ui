package service

import (
	"context"
	"testing"

	"github.com/alireza0/s-ui/core"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
)

// Regression test for the default config of a new installation. Its hijack-dns
// rule has the core answer the DNS queries of clients from the final DNS
// server, and with no server named that used to be the host's own resolver --
// the one that reads /etc/hosts and knows the private zones and reverse
// lookups of the server's network. The final server must not be of that kind.
func TestDefaultConfigAnswersClientsFromPublicResolver(t *testing.T) {
	ctx := core.Context(context.Background(), core.InboundRegistry(), core.OutboundRegistry(),
		core.EndpointRegistry(), core.DNSTransportRegistry(), core.ServiceRegistry(), core.CertificateProviderRegistry())
	var options option.Options
	if err := options.UnmarshalJSONContext(ctx, []byte(defaultConfig)); err != nil {
		t.Fatalf("parse default config: %v", err)
	}
	if options.DNS == nil || options.Route == nil {
		t.Fatal("default config lacks a dns or a route section")
	}
	serverTypes := make(map[string]string)
	for _, server := range options.DNS.Servers {
		serverTypes[server.Tag] = server.Type
	}

	finalType, listed := serverTypes[options.DNS.Final]
	if !listed {
		t.Fatalf("final DNS server %q is not one of the listed servers, so the core falls back on the host's resolver", options.DNS.Final)
	}
	switch finalType {
	case C.DNSTypeLocal, C.DNSTypeHosts, C.DNSTypeDHCP, C.DNSTypeMDNS:
		t.Errorf("client queries are answered by a %s DNS server, which knows the names of the server's network", finalType)
	}
	for i, rule := range options.DNS.Rules {
		t.Errorf("dns rule[%d] (%s) could route client queries to a server other than the final one", i, rule.Type)
	}

	// Once there is more than one server, the core has to be told which of
	// them resolves the domains it dials on its own behalf.
	resolver := options.Route.DefaultDomainResolver
	if resolver == nil || serverTypes[resolver.Server] != C.DNSTypeLocal {
		t.Error("the core's own lookups do not go to the host's resolver")
	}
}
