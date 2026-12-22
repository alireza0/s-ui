package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/alireza0/s-ui/util/common"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/dialer"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
)

// eachRouteRule calls visit for every route rule and every rule inside a
// logical one. index is the place of the top-level rule, which is what
// sing-box and the panel name a rule by.
func eachRouteRule(options option.Options, visit func(index int, rule option.DefaultRule) error) error {
	if options.Route == nil {
		return nil
	}
	var walk func(index int, rule option.Rule) error
	walk = func(index int, rule option.Rule) error {
		if err := visit(index, rule.DefaultOptions); err != nil {
			return err
		}
		for _, inner := range rule.LogicalOptions.Rules {
			if err := walk(index, inner); err != nil {
				return err
			}
		}
		return nil
	}
	for i, rule := range options.Route.Rules {
		if err := walk(i, rule); err != nil {
			return err
		}
	}
	return nil
}

// eachDNSRule is eachRouteRule for the DNS rules.
func eachDNSRule(options option.Options, visit func(index int, rule option.DefaultDNSRule) error) error {
	if options.DNS == nil {
		return nil
	}
	var walk func(index int, rule option.DNSRule) error
	walk = func(index int, rule option.DNSRule) error {
		if err := visit(index, rule.DefaultOptions); err != nil {
			return err
		}
		for _, inner := range rule.LogicalOptions.Rules {
			if err := walk(index, inner); err != nil {
				return err
			}
		}
		return nil
	}
	for i, rule := range options.DNS.Rules {
		if err := walk(i, rule); err != nil {
			return err
		}
	}
	return nil
}

// usesWIFI tells whether a rule looks at the WIFI the host is on. The network
// manager only watches for that when it was made with such a rule.
func usesWIFI(options option.Options) bool {
	found := false
	_ = eachRouteRule(options, func(_ int, rule option.DefaultRule) error {
		found = found || len(rule.WIFISSID)+len(rule.WIFIBSSID) > 0
		return nil
	})
	_ = eachDNSRule(options, func(_ int, rule option.DefaultDNSRule) error {
		found = found || len(rule.WIFISSID)+len(rule.WIFIBSSID) > 0
		return nil
	})
	return found
}

// rulesDuration is the longest a connection can be held up by the rules before
// one of them decides: every sniff and every resolve on its way may wait.
func rulesDuration(options option.Options) time.Duration {
	if options.Route == nil {
		return 0
	}
	var total time.Duration
	for _, rule := range options.Route.Rules {
		action := rule.DefaultOptions.RuleAction
		if rule.Type == C.RuleTypeLogical {
			action = rule.LogicalOptions.RuleAction
		}
		switch action.Action {
		case C.RuleActionTypeSniff:
			if timeout := time.Duration(action.SniffOptions.Timeout); timeout > 0 {
				total += timeout
			} else {
				total += C.ReadPayloadTimeout
			}
		case C.RuleActionTypeResolve:
			if timeout := time.Duration(action.ResolveOptions.Timeout); timeout > 0 {
				total += timeout
			} else {
				total += C.DNSTimeout
			}
		}
	}
	return total
}

// ReferenceErrors are the references of a config that lead nowhere. The core can
// be built with them and fails, if at all, when it starts or uses them.
type ReferenceErrors []error

func (e ReferenceErrors) Error() string { return e[0].Error() }

// itemPlace is where in a list something is, which another save moves.
var itemPlace = regexp.MustCompile(`\[\d+\]`)

// NewError gives what CheckConfig has against a config that it did not have
// against the one before it, or nil. A config that could not even be built says
// nothing about what else was wrong with it.
func NewError(before error, after error) error {
	if before == nil || after == nil {
		return after
	}
	var known, found ReferenceErrors
	if !errors.As(before, &known) {
		return nil
	}
	if !errors.As(after, &found) {
		return after
	}
	seen := map[string]int{}
	for _, err := range known {
		seen[itemPlace.ReplaceAllString(err.Error(), "[]")]++
	}
	for _, err := range found {
		text := itemPlace.ReplaceAllString(err.Error(), "[]")
		if seen[text] == 0 {
			return err
		}
		seen[text]--
	}
	return nil
}

// checkReferences makes sure of what a routing or the base config names and
// sing-box only looks up when a part starts, not when it is made: the rule-sets
// and the preferred_by of a rule, the endpoint or service behind a DNS server,
// HTTP clients, certificate providers and detours. box was made from options,
// and those were read from rawConfig.
func checkReferences(box *Box, options option.Options, rawConfig []byte) error {
	var found ReferenceErrors
	report := func(format string, args ...any) { found = append(found, common.NewErrorf(format, args...)) }

	clients, providers, ruleSets := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, client := range options.HTTPClients {
		clients[client.Tag] = true
	}
	for _, provider := range options.CertificateProviders {
		providers[provider.Tag] = true
	}
	if options.Route != nil {
		for _, ruleSet := range options.Route.RuleSet {
			for _, tag := range ruleSet.Tag {
				ruleSets[tag] = true
			}
		}
		if tag := options.Route.DefaultHTTPClient; tag != "" && !clients[tag] {
			report("route: http_client not found: %s", tag)
		}
	}
	checkRuleSets := func(kind string, index int, tags []string) {
		for _, tag := range tags {
			if !ruleSets[tag] {
				report("%s rule[%d]: rule-set not found: %s", kind, index, tag)
			}
		}
	}
	_ = eachRouteRule(options, func(i int, rule option.DefaultRule) error {
		checkRuleSets("route", i, rule.RuleSet)
		for _, tag := range rule.PreferredBy {
			if outbound, exists := box.outbound.Outbound(tag); !exists {
				report("route rule[%d]: outbound not found: %s", i, tag)
			} else if _, able := outbound.(adapter.OutboundWithPreferredRoutes); !able {
				report("route rule[%d]: outbound type does not support preferred routes: %s", i, outbound.Type())
			}
		}
		return nil
	})
	servers := box.routing.current().transport
	_ = eachDNSRule(options, func(i int, rule option.DefaultDNSRule) error {
		checkRuleSets("DNS", i, rule.RuleSet)
		for _, tag := range rule.PreferredBy {
			if server, exists := servers.Transport(tag); !exists {
				report("DNS rule[%d]: DNS server not found: %s", i, tag)
			} else if _, able := server.(adapter.DNSTransportWithPreferredDomain); !able {
				report("DNS rule[%d]: DNS server type does not support preferred_by: %s", i, server.Type())
			}
		}
		return nil
	})
	if options.DNS != nil {
		sources := map[string]bool{}
		for _, server := range options.DNS.Servers {
			if err := checkServerSource(box, server, sources); err != nil {
				report("DNS server [%s]: %v", server.Tag, err)
			}
		}
	}

	// The rest is found by its key: these are options of nearly everything
	// that dials or listens, nested at different depths in it.
	var root map[string]any
	if err := json.Unmarshal(rawConfig, &root); err != nil {
		return err
	}
	dns, _ := root["dns"].(map[string]any)
	dnsServers, _ := dns["servers"].([]any)
	for _, item := range dnsServers {
		server, _ := item.(map[string]any)
		// These look at their detour when they start, everything else when it
		// dials. The others, local and dhcp, do without it if they have to.
		switch server["type"] {
		case C.DNSTypeUDP, C.DNSTypeTCP, C.DNSTypeTLS, C.DNSTypeHTTPS, C.DNSTypeQUIC, C.DNSTypeHTTP3:
		default:
			continue
		}
		detour, _ := server["detour"].(string)
		if isEmptyDirect(box, detour) {
			report("DNS server [%v]: detour to an empty direct outbound makes no sense: %s", server["tag"], detour)
		}
	}
	for i, detour := range ruleSetDetours(options) {
		// A rule-set that is not cached is downloaded at the start, and the core
		// does not start without it. A running one may still have it in memory.
		if isEmptyDirect(box, detour) {
			report("rule-set[%d]: detour of the HTTP client to an empty direct outbound makes no sense: %s", i, detour)
		}
	}
	for section, value := range root {
		items, isList := value.([]any)
		if !isList {
			items = []any{value}
		}
		for i, item := range items {
			fields, _ := item.(map[string]any)
			path := section
			if isList {
				path = fmt.Sprintf("%s[%d]", section, i)
			}
			listens := section == "inbounds" || section == "services" ||
				section == "endpoints" && fields["type"] == C.TypeOpenVPNServer
			checkNamed(path, fields, listens, box, clients, providers, report)
		}
	}
	if len(found) == 0 {
		return nil
	}
	return found
}

// isEmptyDirect tells whether tag is a direct outbound with no options, which
// sing-box refuses as a detour.
func isEmptyDirect(box *Box, tag string) bool {
	if tag == "" {
		return false
	}
	outbound, exists := box.outbound.Outbound(tag)
	if !exists {
		return false
	}
	direct, isDirect := outbound.(dialer.DirectDialer)
	return isDirect && direct.IsEmpty()
}

// ruleSetDetours gives what the HTTP client of each remote rule-set dials
// through, by the index of the rule-set. The old download_detour is left out:
// for that one sing-box takes any outbound.
func ruleSetDetours(options option.Options) map[int]string {
	detours := map[int]string{}
	if options.Route == nil {
		return detours
	}
	clients := map[string]string{}
	for _, client := range options.HTTPClients {
		clients[client.Tag] = client.Detour
	}
	defaultClient := options.Route.DefaultHTTPClient
	if defaultClient == "" && len(options.HTTPClients) > 0 {
		defaultClient = options.HTTPClients[0].Tag
	}
	for i, ruleSet := range options.Route.RuleSet {
		if ruleSet.Type != C.RuleSetTypeRemote {
			continue
		}
		client := ruleSet.RemoteOptions.HTTPClient
		switch {
		case client != nil && client.Tag != "":
			detours[i] = clients[client.Tag]
		case client != nil && !client.IsEmpty():
			detours[i] = client.Detour
		case ruleSet.RemoteOptions.DownloadDetour == "":
			detours[i] = clients[defaultClient]
		}
	}
	return detours
}

// checkServerSource finds the endpoint or the service that a DNS server takes
// its settings from. An endpoint has room for one such server; sources are the
// endpoints that were found for the servers before.
func checkServerSource(box *Box, server option.DNSServerOptions, sources map[string]bool) error {
	var tag, endpointType string
	switch options := server.Options.(type) {
	case *option.TailscaleDNSServerOptions:
		tag, endpointType = options.Endpoint, C.TypeTailscale
	case *option.OpenVPNDNSServerOptions:
		tag, endpointType = options.Endpoint, C.TypeOpenVPNClient
	case *option.OpenConnectDNSServerOptions:
		tag, endpointType = options.Endpoint, C.TypeOpenConnect
	case *option.ResolvedDNSServerOptions:
		if found, exists := box.service.Get(options.Service); !exists {
			return common.NewErrorf("service not found: %s", options.Service)
		} else if found.Type() != C.TypeResolved {
			return common.NewErrorf("service is not resolved: %s", options.Service)
		}
		return nil
	default:
		return nil
	}
	if found, exists := box.endpoint.Get(tag); !exists {
		return common.NewErrorf("endpoint not found: %s", tag)
	} else if found.Type() != endpointType {
		return common.NewErrorf("endpoint is not %s: %s", endpointType, tag)
	}
	if sources[tag] {
		return common.NewErrorf("only one DNS server is allowed for an endpoint: %s", tag)
	}
	sources[tag] = true
	return nil
}

// checkNamed looks through one object of the config for the detours, HTTP
// clients and certificate providers it names. The detour of something that
// listens is an inbound, and not looked at.
func checkNamed(path string, fields map[string]any, listens bool, box *Box, clients map[string]bool, providers map[string]bool, report func(format string, args ...any)) {
	for key, value := range fields {
		tag, isTag := value.(string)
		child, _ := value.(map[string]any)
		switch key {
		case "predefined", "headers":
			// their keys are host and header names
			continue
		case "detour", "download_detour":
			if isTag && tag != "" && !(listens && key == "detour") {
				if _, found := box.outbound.Outbound(tag); !found {
					report("%s: outbound detour not found: %s", path, tag)
				}
			}
		case "http_client":
			if child != nil {
				tag, _ = child["tag"].(string)
			}
			if tag != "" && !clients[tag] {
				report("%s: http_client not found: %s", path, tag)
			}
		case "certificate_provider":
			if isTag && tag != "" && !providers[tag] {
				report("%s: certificate provider not found: %s", path, tag)
			}
		}
		if child != nil {
			checkNamed(path+"."+key, child, key == "stun", box, clients, providers, report)
		}
		if list, isList := value.([]any); isList {
			for i, item := range list {
				inner, _ := item.(map[string]any)
				checkNamed(fmt.Sprintf("%s.%s[%d]", path, key, i), inner, false, box, clients, providers, report)
			}
		}
	}
}
