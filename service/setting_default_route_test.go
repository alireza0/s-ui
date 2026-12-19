package service

import (
	"context"
	"net/netip"
	"testing"

	"github.com/alireza0/s-ui/core"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// A new installation must not hand its proxy clients the destinations that
// only the server itself can reach. The default route section used to have no
// rule on the destination address, so the default direct outbound connected
// any client to services listening on 127.0.0.1, to the internal network and
// to the cloud metadata address.
func TestDefaultConfigRefusesInternalDestinations(t *testing.T) {
	ctx := core.Context(context.Background(), core.InboundRegistry(), core.OutboundRegistry(),
		core.EndpointRegistry(), core.DNSTransportRegistry(), core.ServiceRegistry(), core.CertificateProviderRegistry())
	var options option.Options
	if err := options.UnmarshalJSONContext(ctx, []byte(defaultConfig)); err != nil {
		t.Fatalf("parse default config: %v", err)
	}
	if options.Route == nil {
		t.Fatal("default config has no route section")
	}
	rules := make([]adapter.Rule, 0, len(options.Route.Rules))
	for i, ruleOptions := range options.Route.Rules {
		rule, err := R.NewRule(ctx, log.NewNOPFactory().Logger(), ruleOptions, false)
		if err != nil {
			t.Fatalf("rule[%d]: %v", i, err)
		}
		rules = append(rules, rule)
	}

	// refused goes through the rules in order, as the router does, and reports
	// whether one of them rejects the destination. The real resolve action
	// needs a running DNS router, so resolved takes the place of its answer:
	// the addresses of a name become visible only to rules that follow a
	// resolve action.
	refused := func(destination M.Socksaddr, resolved ...netip.Addr) bool {
		metadata := adapter.InboundContext{Network: N.NetworkTCP, Destination: destination}
		for _, rule := range rules {
			metadata.ResetRuleCache()
			if !rule.Match(&metadata) {
				continue
			}
			switch rule.Action().(type) {
			case *R.RuleActionResolve:
				metadata.DestinationAddresses = resolved
			case *R.RuleActionReject:
				return true
			case *R.RuleActionRoute:
				return false
			}
		}
		return false
	}

	for _, address := range []string{
		"127.0.0.1", "127.0.0.2", "0.0.0.0", "::1", "::", "::ffff:127.0.0.1",
		"10.0.0.1", "172.17.0.1", "192.168.1.1", "fd00::1",
		"169.254.169.254", "fe80::1",
		"100.100.100.200",
		// written as IPv4-mapped IPv6, these are dialled as the same hosts
		"::ffff:10.0.0.1", "::ffff:169.254.169.254", "::ffff:100.100.100.200",
	} {
		if !refused(M.ParseSocksaddrHostPort(address, 80)) {
			t.Errorf("%s is not refused and goes to the default outbound", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "203.0.113.7", "100.63.255.255", "100.128.0.1", "::ffff:1.1.1.1", "2606:4700:4700::1111"} {
		if refused(M.ParseSocksaddrHostPort(address, 80)) {
			t.Errorf("%s is public but refused", address)
		}
	}

	name := M.ParseSocksaddrHostPort("internal.example.com", 80)
	if !refused(name, netip.MustParseAddr("127.0.0.1")) {
		t.Error("a name resolving to 127.0.0.1 goes to the default outbound")
	}
	if !refused(name, netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("10.0.0.1")) {
		t.Error("a name with a private address among its answers goes to the default outbound")
	}
	if refused(name, netip.MustParseAddr("1.1.1.1")) {
		t.Error("a name resolving to a public address is refused")
	}
}
