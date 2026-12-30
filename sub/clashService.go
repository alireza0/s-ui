package sub

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"

	"gopkg.in/yaml.v3"
)

type ClashService struct {
	service.SettingService
	JsonService
	LinkService
}

const basicClashConfig = `mixed-port: 7890
allow-lan: false
mode: rule
log-level: info
external-controller: 127.0.0.1:9090
tun:
  enable: true
  stack: system
  auto-route: true
  auto-detect-interface: true
  dns-hijack:
    - any:53
dns:
  enable: true
  ipv6: false
  enhanced-mode: fake-ip
  fake-ip-range: 198.18.0.1/16
  default-nameserver:
    - 8.8.8.8
    - 1.1.1.1
  nameserver:
    - https://doh.pub/dns-query
    - https://1.0.0.1/dns-query
  fallback:
    - tcp://9.9.9.9:53
  fake-ip-filter:
    - "*.lan"
    - localhost
    - "*.local"
rules:
  - GEOIP,Private,DIRECT
  - MATCH,Proxy
`

const ProxyGroups = `- name: Proxy
  type: select
  proxies: []
- name: Auto
  type: url-test
  proxies: []
  url: http://www.gstatic.com/generate_204
  interval: 300
  tolerance: 50
`

// asBool reads a JSON bool without asserting. sing-box options reach here as
// map[string]interface{} straight from the database, where a key can be absent,
// null, or a string from an older schema -- and a bare assertion on any of
// those panics inside the subscription handler.
func asBool(v interface{}) bool {
	b, _ := v.(bool)
	return b
}

// scalar hands back a string, a number or a bool and nothing else. The nodes of
// an external subscription reach the converter the way their provider wrote
// them, and none of the Clash fields read through here holds an object or a
// list -- copied over untouched, yaml.Marshal writes the whole of it out and
// needs many times its size in memory to do so.
func scalar(v interface{}) interface{} {
	switch v.(type) {
	case string, bool, int, float64:
		return v
	}
	return nil
}

func (s *ClashService) GetClash(subId string) (*string, []string, error) {

	client, inDatas, err := s.getData(subId)
	if err != nil {
		return nil, nil, err
	}
	restorePinnedCertificates(inDatas)

	outbounds, outTags, err := s.getOutbounds(client.Config, inDatas, nodeRemark(&s.SettingService, client))
	if err != nil {
		return nil, nil, err
	}

	basicConfig, err := s.getClashConfig()
	if err != nil || len(basicConfig) == 0 {
		basicConfig = basicClashConfig
	}

	extOutbounds, extTags := s.LinkService.GetExternalOutboundsForClash(&client.Links)
	renameTakenTags(extOutbounds, extTags, append(clashTakenNames(basicConfig), *outTags...))
	*outbounds = append(*outbounds, extOutbounds...)
	*outTags = append(*outTags, extTags...)

	resultStr, err := s.ConvertToClashMeta(outbounds, basicConfig)
	if err != nil {
		return nil, nil, err
	}

	updateInterval, _ := s.SettingService.GetSubUpdates()
	headers := util.GetHeaders(client, updateInterval)

	return &resultStr, headers, nil
}

// restorePinnedCertificates puts the server certificate back into the out_json
// of every pinned inbound. addTls omits it there because sing-box rejects a
// certificate alongside certificate_public_key_sha256, yet Clash's fingerprint
// hashes the whole certificate, not its public key, and so needs the
// certificate -- read from the server half, like prepareTls does for links.
// Lacking it, a self-signed inbound was served with skip-cert-verify and no
// pin. Only this request's copies change; nothing is written to the database.
func restorePinnedCertificates(inbounds []*model.Inbound) {
	for _, inbound := range inbounds {
		if inbound.Tls == nil {
			continue
		}
		var outJson, tlsServer map[string]interface{}
		if json.Unmarshal(inbound.OutJson, &outJson) != nil || json.Unmarshal(inbound.Tls.Server, &tlsServer) != nil {
			continue
		}
		tls, _ := outJson["tls"].(map[string]interface{})
		if tls["certificate_public_key_sha256"] == nil {
			continue
		}
		certPEM := util.CertPEMFromTLS(tlsServer)
		if certPEM == "" {
			continue
		}
		tls["certificate"] = certPEM
		if restored, err := json.Marshal(outJson); err == nil {
			inbound.OutJson = restored
		}
	}
}

// clashTakenNames returns the names that exist in a Clash profile before the
// nodes are put in: the policies Mihomo has built in, the default groups, and
// whatever proxies and groups the template defines. Mihomo keeps proxies and
// groups in a single namespace, so both count.
func clashTakenNames(basicConfig string) []string {
	names := []string{"DIRECT", "REJECT", "REJECT-DROP", "PASS", "COMPATIBLE", "GLOBAL", "Proxy", "Auto"}
	var template map[string]interface{}
	if err := yaml.Unmarshal([]byte(basicConfig), &template); err != nil {
		return names
	}
	for _, key := range []string{"proxies", "proxy-groups"} {
		for _, item := range proxyGroupList(template[key]) {
			if name, ok := item["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

func (s *ClashService) getClashConfig() (string, error) {
	subClashExt, err := s.SettingService.GetSubClashExt()
	if err != nil {
		return "", err
	}

	return subClashExt, nil
}

func (s *ClashService) ConvertToClashMeta(outbounds *[]map[string]interface{}, basicConfig string) (string, error) {
	var proxies []interface{}
	proxyTags := make([]string, 0)
	defaultUdp, _ := s.SettingService.GetSubClashUdp()
	for _, obMap := range *outbounds {

		t, _ := obMap["type"].(string)
		if t == "selector" || t == "urltest" || t == "direct" {
			continue
		}
		// Clash has no hysteria realm, and without it there is no address to
		// reach the server at.
		if _, viaRealm := obMap["realm"]; viaRealm {
			continue
		}

		proxy := make(map[string]interface{})
		proxy["name"] = obMap["tag"]
		proxy["type"] = t

		server, _ := obMap["server"].(string)
		proxy["server"] = util.NormalizeHost(server)

		proxy["port"] = scalar(obMap["server_port"])

		switch t {
		case "vmess", "vless", "tuic":
			proxy["uuid"] = scalar(obMap["uuid"])
			if t == "vmess" {
				if alterId, ok := obMap["alter_id"].(float64); ok {
					proxy["alterId"] = int(alterId)
				} else {
					proxy["alterId"] = 0
				}
				proxy["cipher"] = "auto"
			}
			if t == "vless" {
				if flow, ok := obMap["flow"].(string); ok {
					proxy["flow"] = flow
				}
				if encryption, ok := obMap["encryption"].(string); ok && encryption != "" {
					proxy["encryption"] = encryption
				}
			}
			if t == "tuic" {
				proxy["password"] = scalar(obMap["password"])
				if congestion_control, ok := obMap["congestion_control"].(string); ok {
					proxy["congestion-controller"] = congestion_control
				}
			}
		case "trojan":
			proxy["password"] = scalar(obMap["password"])
		case "socks", "http":
			if t == "socks" {
				proxy["type"] = "socks5"
			}
			proxy["username"] = scalar(obMap["username"])
			proxy["password"] = scalar(obMap["password"])
		case "hysteria", "hysteria2":
			if _, ok := obMap["up_mbps"].(float64); ok {
				proxy["up"] = obMap["up_mbps"]
			}
			if _, ok := obMap["down_mbps"].(float64); ok {
				proxy["down"] = obMap["down_mbps"]
			}
			if t == "hysteria" {
				proxy["auth-str"] = scalar(obMap["auth_str"])
				if obfs, ok := obMap["obfs"].(string); ok {
					proxy["obfs"] = obfs
				}
			} else {
				proxy["password"] = scalar(obMap["password"])
				if profile, ok := obMap["bbr_profile"].(string); ok && profile != "" {
					proxy["bbr-profile"] = profile
				}
				if obfs, ok := obMap["obfs"].(map[string]interface{}); ok {
					proxy["obfs"] = scalar(obfs["type"])
					proxy["obfs-password"] = scalar(obfs["password"])
					for _, bound := range []string{"min", "max"} {
						var size int
						switch value := obfs[bound+"_packet_size"].(type) {
						case int:
							size = value
						case float64:
							size = int(value)
						}
						if size > 0 {
							proxy["obfs-"+bound+"-packet-size"] = size
						}
					}
				}
			}

			if portLists, ok := obMap["server_ports"].([]interface{}); ok && len(portLists) > 0 {
				var ports []string
				for _, portList := range portLists {
					portRange, _ := portList.(string)
					ports = append(ports, strings.ReplaceAll(portRange, ":", "-"))
				}
				proxy["ports"] = strings.Join(ports, ",")
			}
		case "anytls":
			proxy["password"] = scalar(obMap["password"])
		case "naive":
			// Naive runs over TLS only; sing-box refuses it without as well.
			tls, _ := obMap["tls"].(map[string]interface{})
			if !asBool(tls["enabled"]) {
				continue
			}
			// Mihomo's naive has no field for these either.
			util.StripNaiveTls(obMap)
			proxy["username"] = scalar(obMap["username"])
			proxy["password"] = scalar(obMap["password"])
			if asBool(obMap["quic"]) {
				proxy["protocol"] = "quic"
			}
			// Either a bool or an object, sing-box takes both.
			uot := asBool(obMap["udp_over_tcp"])
			if options, ok := obMap["udp_over_tcp"].(map[string]interface{}); ok {
				uot = asBool(options["enabled"])
			}
			if uot {
				proxy["udp"] = true
				proxy["udp-over-tcp"] = true
			}
			// Mihomo rejects the whole profile over a value out of range.
			if n, ok := obMap["insecure_concurrency"].(float64); ok && n >= 1 && n <= math.MaxInt32 {
				proxy["insecure-concurrency"] = int(n)
			}
		case "shadowsocks":
			proxy["type"] = "ss"
			proxy["cipher"] = scalar(obMap["method"])
			proxy["password"] = scalar(obMap["password"])
			if network, ok := obMap["network"].(string); ok && network != "tcp" {
				proxy["udp"] = true
			}
			if uot, ok := obMap["udp_over_tcp"].(bool); ok && uot {
				proxy["udp-over-tcp"] = true
			}
		default:
			continue
		}

		// Mihomo keeps UDP off unless the proxy opts in
		if defaultUdp {
			switch proxy["type"] {
			case "vmess", "vless":
				proxy["udp"] = true
				proxy["packet-encoding"] = "xudp"
			case "trojan", "ss", "socks5", "anytls":
				proxy["udp"] = true
			}
		}

		// TLS params
		tls, isTls := obMap["tls"].(map[string]interface{})
		if isTls {
			tlsEnabled, ok := tls["enabled"].(bool)
			if ok && !tlsEnabled {
				isTls = false
			}
		}
		if isTls {
			proxy["tls"] = scalar(tls["enabled"])

			switch t {
			case "hysteria", "hysteria2", "tuic":
				proxy["alpn"] = []string{"h3"}
			default:
				switch alpn := tls["alpn"].(type) {
				case []string, []interface{}:
					// Strings only; an external node may have put anything in the list.
					proxy["alpn"] = proxyNames(alpn)
				}
			}

			// Add reality if exists
			// Comma-ok on enabled as well: a config written by hand, or one
			// carried over from an older schema, can leave the key absent and
			// the bare assertion took the subscription endpoint down.
			if reality, ok := tls["reality"].(map[string]interface{}); ok && asBool(reality["enabled"]) {
				reality_opts := make(map[string]interface{})
				if pbk, ok := reality["public_key"].(string); ok {
					reality_opts["public-key"] = pbk
				}
				if sid, ok := reality["short_id"].(string); ok {
					reality_opts["short-id"] = sid
				}
				proxy["reality-opts"] = reality_opts
			}
			if utls, ok := tls["utls"].(map[string]interface{}); ok {
				if enabled, ok := utls["enabled"].(bool); ok && enabled {
					if fp, ok := utls["fingerprint"].(string); ok {
						proxy["client-fingerprint"] = fp
					}
				}
			}
			if sni, ok := tls["server_name"].(string); ok {
				if t == "vless" || t == "vmess" {
					proxy["servername"] = sni
				} else {
					proxy["sni"] = sni
				}
			}
			if insecure, ok := tls["insecure"].(bool); ok && insecure {
				proxy["skip-cert-verify"] = insecure
			}
			if t == "naive" {
				// It can neither skip verification nor check a fingerprint, so a
				// self-signed certificate is handed over as the trusted root.
				if ca := util.SelfSignedCertPEM(util.CertPEMFromTLS(tls)); ca != "" {
					proxy["ca"] = ca
				}
			} else if fp := util.CertSha256Hex(util.CertPEMFromTLS(tls)); fp != "" {
				proxy["fingerprint"] = fp
			} else if pin, ok := tls["pinSHA256"].(string); ok && pin != "" {
				// an external link's own pin, set by util.GetOutboundForClash
				proxy["fingerprint"] = pin
			}
			// ech outbounds
			if ech, ok := tls["ech"].(map[string]interface{}); ok && asBool(ech["enabled"]) {
				// Mihomo takes the bare base64 ECHConfigList, without the PEM
				// armour lines the panel stores around it.
				echOpts := map[string]interface{}{"enable": true}
				if config := util.ECHConfigBase64(ech["config"]); config != "" {
					echOpts["config"] = config
				}
				if name, ok := ech["query_server_name"].(string); ok && name != "" {
					echOpts["query-server-name"] = name
				}
				proxy["ech-opts"] = echOpts
			}
		}

		// Transport if exist
		if transport, ok := obMap["transport"].(map[string]interface{}); ok {
			tt, _ := transport["type"].(string)
			switch tt {
			case "http":
				httpOpts := make(map[string]interface{})
				if path, ok := transport["path"].([]interface{}); ok && len(path) > 0 {
					httpOpts["path"] = scalar(path[0])
				} else if path, ok := transport["path"].(string); ok {
					httpOpts["path"] = path
				}
				if host, ok := transport["host"].([]interface{}); ok && len(host) > 0 {
					httpOpts["host"] = scalar(host[0])
				}
				if isTls {
					proxy["network"] = "h2"
					proxy["h2-opts"] = httpOpts
				} else {
					proxy["network"] = "http"
					proxy["http-opts"] = map[string]interface{}{"path": []interface{}{httpOpts["path"]}, "host": httpOpts["host"]}
				}
			case "ws", "httpupgrade":
				proxy["network"] = "ws"
				wsOpts := make(map[string]interface{})
				if path, ok := transport["path"].(string); ok {
					wsOpts["path"] = path
				}
				wsHeaders := make(map[string]interface{})
				// A server may require any of the headers. Clash takes one value
				// for each, so the first one of a list is used. Host is spelled one
				// way so the fallback below cannot add a second one.
				if headers, ok := transport["headers"].(map[string]interface{}); ok {
					for name, v := range headers {
						if strings.EqualFold(name, "Host") {
							name = "Host"
						}
						if arr, ok := v.([]interface{}); ok {
							if len(arr) > 0 {
								wsHeaders[name] = scalar(arr[0])
							}
						} else {
							wsHeaders[name] = scalar(v)
						}
					}
				}
				if _, hasHost := wsHeaders["Host"]; !hasHost {
					if host, ok := transport["host"].(string); ok && host != "" {
						wsHeaders["Host"] = host
					} else if isTls {
						if sni, ok := tls["server_name"].(string); ok && sni != "" {
							wsHeaders["Host"] = sni
						}
					}
				}
				if len(wsHeaders) > 0 {
					wsOpts["headers"] = wsHeaders
				}
				if ed, ok := transport["early_data_header_name"].(string); ok {
					wsOpts["early-data-header-name"] = ed
				}
				// Without max-early-data the client ignores the header name.
				if maxED, ok := transport["max_early_data"].(float64); ok && maxED > 0 {
					wsOpts["max-early-data"] = int(maxED)
				}
				if tt == "httpupgrade" {
					wsOpts["v2ray-http-upgrade"] = true
				}
				proxy["ws-opts"] = wsOpts
			case "xhttp":
				proxy["network"] = "xhttp"
				proxy["xhttp-opts"] = xhttpOptsFromTransport(transport)
			case "grpc":
				proxy["network"] = "grpc"
				grpcOpts := make(map[string]interface{})
				if service_name, ok := transport["service_name"].(string); ok {
					grpcOpts["grpc-service-name"] = service_name
				}
				proxy["grpc-opts"] = grpcOpts
			}
		}

		// Multiplex
		if mux, ok := obMap["multiplex"].(map[string]interface{}); ok {
			if enabled, ok := mux["enabled"].(bool); ok && enabled {
				smux := make(map[string]interface{})
				smux["enabled"] = true
				if protocol, ok := mux["protocol"].(string); ok {
					smux["protocol"] = protocol
				}
				if _, ok := mux["max_connections"].(float64); ok {
					smux["max-connections"] = mux["max_connections"]
				}
				if _, ok := mux["min_streams"].(float64); ok {
					smux["min-streams"] = mux["min_streams"]
				}
				if _, ok := mux["max_streams"].(float64); ok {
					smux["max-streams"] = mux["max_streams"]
				}
				if _, ok := mux["padding"].(bool); ok {
					smux["padding"] = mux["padding"]
				}
				if brutal, ok := mux["brutal"].(map[string]interface{}); ok {
					if enabled, ok := brutal["enabled"].(bool); ok && enabled {
						brutalOpts := make(map[string]interface{})
						brutalOpts["enabled"] = true
						if _, ok := brutal["up_mbps"].(float64); ok {
							brutalOpts["up"] = brutal["up_mbps"]
						}
						if _, ok := brutal["down_mbps"].(float64); ok {
							brutalOpts["down"] = brutal["down_mbps"]
						}
						smux["brutal-opts"] = brutalOpts
					}
				}
				proxy["smux"] = smux
			}
		}

		proxies = append(proxies, proxy)
		proxyTags = append(proxyTags, obMap["tag"].(string))
	}

	// Merge proxies and proxy groups if exist
	var output map[string]interface{}
	err := yaml.Unmarshal([]byte(basicConfig), &output)
	if err != nil {
		logger.Error(err.Error())
	}

	if p, ok := output["proxies"].([]interface{}); ok {
		output["proxies"] = append(p, proxies...)
	} else {
		output["proxies"] = proxies
	}

	noDefGrp, _ := s.SettingService.GetSubClashNoDefGrp()
	sprtAll, _ := s.SettingService.GetSubClashSprtAll()
	if err := buildProxyGroups(output, proxyTags, noDefGrp, sprtAll); err != nil {
		return "", err
	}

	result, err := yaml.Marshal(output)
	if err != nil {
		return "", err
	}
	return string(result), nil
}

func buildProxyGroups(output map[string]interface{}, proxyTags []string, noDefGrp bool, sprtAll bool) error {
	customGroups := proxyGroupList(output["proxy-groups"])
	proxyGroups := mergeProxyGroups(nil, customGroups)

	if !noDefGrp {
		var defaultGroups []map[string]interface{}
		if err := yaml.Unmarshal([]byte(ProxyGroups), &defaultGroups); err != nil {
			return err
		}
		defaultGroups[1]["proxies"] = proxyTags
		defaultGroups[0]["proxies"] = append([]string{defaultGroups[1]["name"].(string)}, proxyTags...)
		// Don't inject a duplicate "Auto" if the user already defines one.
		if hasGroupNamed(customGroups, "Auto") {
			defaultGroups = defaultGroups[:1]
			defaultGroups[0]["proxies"] = proxyTags
		}
		proxyGroups = mergeProxyGroups(defaultGroups, customGroups)
	}

	known := clashKnownNames(output["proxies"], proxyGroups)
	if len(proxyGroups) > 0 || !noDefGrp {
		resolveProxyGroupTags(proxyGroups, proxyTags, sprtAll, known)
		output["proxy-groups"] = proxyGroups
	}
	dropRulesWithUnknownTarget(output, known)
	return nil
}

// clashBuiltinTargets are the names Mihomo defines itself, so a group or a
// rule may point at them whatever proxies the client has.
var clashBuiltinTargets = map[string]bool{
	"DIRECT": true, "REJECT": true, "REJECT-DROP": true, "PASS": true, "COMPATIBLE": true, "GLOBAL": true,
}

// clashKnownNames collects every name a group member or a rule target can
// resolve to in this client's profile: its proxies (the template's own and the
// ones built for the client), its proxy groups and Mihomo's built-in targets.
// One template serves every client, and a client with access to fewer inbounds
// lacks some of the proxies it names; Mihomo rejects the whole profile over a
// single unknown name.
func clashKnownNames(proxies interface{}, groups []map[string]interface{}) map[string]bool {
	known := make(map[string]bool)
	if list, ok := proxies.([]interface{}); ok {
		for _, item := range list {
			if proxy, ok := item.(map[string]interface{}); ok {
				if name, ok := proxy["name"].(string); ok {
					known[name] = true
				}
			}
		}
	}
	for _, group := range groups {
		if name, ok := group["name"].(string); ok {
			known[name] = true
		}
	}
	return known
}

func isKnownClashName(name string, known map[string]bool) bool {
	return known[name] || clashBuiltinTargets[strings.ToUpper(name)]
}

// hasProxySource reports whether a group draws proxies from somewhere other
// than its proxies list, which lets Mihomo accept it with that list empty.
func hasProxySource(group map[string]interface{}) bool {
	if use, ok := group["use"].([]interface{}); ok && len(use) > 0 {
		return true
	}
	for _, key := range []string{"include-all", "include-all-proxies", "include-all-providers"} {
		if asBool(group[key]) {
			return true
		}
	}
	return false
}

// dropRulesWithUnknownTarget removes the rules that send traffic to a name this
// client's profile does not define, so that traffic falls through to the rules
// after them. A MATCH rule is left alone: without it everything unmatched would
// go out directly, and a profile that fails to load says more than one that
// quietly stops proxying.
func dropRulesWithUnknownTarget(output map[string]interface{}, known map[string]bool) {
	if rules, ok := output["rules"].([]interface{}); ok {
		output["rules"] = rulesWithKnownTarget(rules, known)
	}
	if subRules, ok := output["sub-rules"].(map[string]interface{}); ok {
		for name, list := range subRules {
			if rules, ok := list.([]interface{}); ok {
				subRules[name] = rulesWithKnownTarget(rules, known)
			}
		}
	}
}

func rulesWithKnownTarget(rules []interface{}, known map[string]bool) []interface{} {
	kept := make([]interface{}, 0, len(rules))
	for _, item := range rules {
		if rule, ok := item.(string); ok {
			if target := clashRuleTarget(rule); target != "" && !isKnownClashName(target, known) {
				continue
			}
		}
		kept = append(kept, item)
	}
	return kept
}

// clashRuleTarget returns the proxy or group a rule sends traffic to, or "" for
// a rule whose target is not a proxy name (MATCH, SUB-RULE) or that cannot be
// read. The target is the last field, ahead of the no-resolve and src options;
// logical rules nest commas only before it.
func clashRuleTarget(rule string) string {
	fields := strings.Split(rule, ",")
	ruleType := strings.ToUpper(strings.TrimSpace(fields[0]))
	if len(fields) < 3 || ruleType == "MATCH" || ruleType == "SUB-RULE" {
		return ""
	}
	for i := len(fields) - 1; i >= 2; i-- {
		field := strings.TrimSpace(fields[i])
		if strings.EqualFold(field, "no-resolve") || strings.EqualFold(field, "src") {
			continue
		}
		return field
	}
	return ""
}

func proxyGroupList(pg interface{}) []map[string]interface{} {
	switch list := pg.(type) {
	case []map[string]interface{}:
		return list
	case []interface{}:
		groups := make([]map[string]interface{}, 0, len(list))
		for _, item := range list {
			if group, ok := item.(map[string]interface{}); ok {
				groups = append(groups, group)
			}
		}
		return groups
	}
	return nil
}

func mergeProxyGroups(base, extra []map[string]interface{}) []map[string]interface{} {
	groups := make([]map[string]interface{}, 0, len(base)+len(extra))
	index := make(map[string]int)

	for _, group := range append(base, extra...) {
		if gname, ok := group["name"].(string); ok {
			if i, exists := index[gname]; exists {
				mergeProxyGroup(groups[i], group)
				continue
			}
			index[gname] = len(groups)
		}
		groups = append(groups, group)
	}
	return groups
}

func mergeProxyGroup(dst, src map[string]interface{}) {
	for key, value := range src {
		switch key {
		case "name":
			continue
		case "proxies":
			dst["proxies"] = appendProxyNames(proxyNames(dst["proxies"]), proxyNames(value))
		default:
			if _, exists := dst[key]; !exists {
				dst[key] = value
			}
		}
	}
}

// resolveProxyGroupTags fills each group's proxies list for this client. Names
// the client's profile does not define are dropped, and a group left with
// nothing to choose from gets the client's own proxies, so the rules pointing
// at it still proxy the traffic -- through the servers this client may use.
func resolveProxyGroupTags(groups []map[string]interface{}, proxyTags []string, sprtAll bool, known map[string]bool) {
	for _, group := range groups {
		proxies := proxyNames(group["proxies"])
		if sprtAll {
			proxies = expandAllProxyTag(proxies, proxyTags)
		}
		if filter, _ := group["filter"].(string); filter != "" {
			proxies = appendProxyNames(proxies, filteredProxyTags(proxyTags, filter))
		}
		kept := proxies[:0]
		for _, name := range proxies {
			// With "Support 'all'" off, a literal "all" is the client's to read.
			if isKnownClashName(name, known) || (!sprtAll && strings.EqualFold(name, "all")) {
				kept = append(kept, name)
			}
		}
		proxies = kept
		if len(proxies) == 0 && !hasProxySource(group) {
			proxies = append([]string(nil), proxyTags...)
			if len(proxies) == 0 {
				proxies = []string{"DIRECT"}
			}
		}
		if len(proxies) > 0 {
			group["proxies"] = proxies
		} else {
			delete(group, "proxies")
		}
	}
}

func expandAllProxyTag(proxies []string, proxyTags []string) []string {
	// Gather every name first and deduplicate at the end: appendProxyNames
	// builds a fresh map and slice per call, so one call per name is quadratic.
	names := make([]string, 0, len(proxies)+len(proxyTags))
	expanded := false
	for _, proxy := range proxies {
		if !strings.EqualFold(proxy, "all") {
			names = append(names, proxy)
		} else if !expanded {
			// Only the first "all" counts; another one adds no new tag.
			names = append(names, proxyTags...)
			expanded = true
		}
	}
	return appendProxyNames(nil, names)
}

func filteredProxyTags(proxyTags []string, filter string) []string {
	re, err := regexp.Compile(filter)
	if err != nil {
		logger.Warning("sub: invalid Clash proxy-group filter:", err)
		return nil
	}
	var result []string
	for _, tag := range proxyTags {
		if re.MatchString(tag) {
			result = append(result, tag)
		}
	}
	return result
}

func proxyNames(value interface{}) []string {
	switch list := value.(type) {
	case []string:
		return append([]string(nil), list...)
	case []interface{}:
		proxies := make([]string, 0, len(list))
		for _, item := range list {
			if name, ok := item.(string); ok {
				proxies = append(proxies, name)
			}
		}
		return proxies
	}
	return nil
}

func appendProxyNames(proxies []string, names []string) []string {
	seen := make(map[string]bool, len(proxies)+len(names))
	result := make([]string, 0, len(proxies)+len(names))
	for _, name := range append(proxies, names...) {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		result = append(result, name)
	}
	return result
}

func hasGroupNamed(groups []map[string]interface{}, name string) bool {
	for _, group := range groups {
		if gname, ok := group["name"].(string); ok && gname == name {
			return true
		}
	}
	return false
}
