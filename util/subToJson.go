package util

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"golang.org/x/sync/singleflight"
)

// maxExternalBody caps what an external subscription may return. The response
// used to be read with io.ReadAll straight into memory, so a URL an operator
// pasted once -- or a host that was later taken over -- could answer with an
// endless stream and take the panel down with it.
//
// The size follows from what the body expands into, not from the read itself:
// a single link with alpn=a,a,a,... takes several hundred times its length in
// memory once it is a Clash config, which came to 3 GiB at the former 8 MiB.
const maxExternalBody = 512 << 10 // 512 KiB

// maxExternalOutbounds caps how many outbounds a single external subscription
// may contribute. The body limit cannot do that by itself: 11 bytes make a
// complete outbound, so 512 KiB holds 47,000 of them, and each costs well over
// ten kilobytes of memory when rendered into a Clash config -- most of a
// gigabyte for one refresh of one client's subscription.
const maxExternalOutbounds = 2000

// maxExternalHeader is the matching cap for the header of each response. By
// default net/http reads up to 10 MiB of it, stores each line as a map entry
// and holds every response of a redirect chain until the chain is over, so a
// provider sending only header names made one fetch cost over a gigabyte.
const maxExternalHeader = 64 << 10 // 64 KiB

// externalClient verifies certificates. InsecureSkipVerify was set here, which
// is exactly the wrong trade for this call: the response is turned into client
// configurations, so anyone able to intercept it chooses the servers every
// client of the panel then connects to.
var externalClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext:     dialExternal,
		// An idle connection is handed out again without dialling, so
		// dialExternal never sees that request: a connection to an inside
		// address the operator named for one subscription would then carry
		// another provider's redirect to the same address.
		DisableKeepAlives: true,
		// The header is parsed before Get returns; it can only be bounded here.
		MaxResponseHeaderBytes: maxExternalHeader,
	},
}

// operatorAddress is the context key under which getExternal stores the
// host:port of a URL whose host is the destination itself, not a name for it.
type operatorAddress struct{}

// dialExternal connects to public addresses only. The operator picks the URL
// of an external subscription, but its redirects and DNS records belong to the
// provider, and the response is passed on to anyone who requests the
// subscription -- without this a provider could make the panel fetch services
// on loopback or the LAN and hand them to a subscriber. The address checked is
// the one the socket is about to connect to, after resolution, however the
// host was written. The single exception is the host:port that the operator
// typed into the URL as such.
func dialExternal(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{}
	if ctx.Value(operatorAddress{}) != address {
		dialer.Control = func(_, resolved string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(resolved)
			if err != nil {
				return err
			}
			if !isPublicAddr(addrPort.Addr()) {
				return common.NewErrorf("non-public address %s refused: only an address written into the subscription URL itself may be one", resolved)
			}
			return nil
		}
	}
	return dialer.DialContext(ctx, network, address)
}

// 100.64.0.0/10 (RFC 6598) is an inside range that net/netip has no predicate
// for: carrier-grade NAT, overlay networks and the metadata service of some
// clouds use it.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// isPublicAddr reports whether addr lies outside the loopback, private,
// link-local (where cloud metadata is served), shared, multicast and
// unspecified ranges. An IPv4-mapped IPv6 address counts as its IPv4 address.
func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsGlobalUnicast() && !addr.IsPrivate() && !sharedAddressSpace.Contains(addr)
}

// getExternal requests url. When its host is an IP address or localhost, the
// operator has chosen the destination directly, and that one may be an inside
// address -- exactly this host and port, not whatever it redirects to. A DNS
// name gets no such allowance: what it resolves to is decided by whoever
// controls its zone.
func getExternal(url string) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	host, port := request.URL.Hostname(), request.URL.Port()
	if port == "" {
		port = "443"
		if request.URL.Scheme == "http" {
			port = "80"
		}
	}
	if _, err := netip.ParseAddr(host); err == nil || strings.EqualFold(host, "localhost") {
		ctx := context.WithValue(request.Context(), operatorAddress{}, net.JoinHostPort(host, port))
		request = request.WithContext(ctx)
	}
	return externalClient.Do(request)
}

// externalFetches keeps a single fetch per URL in flight: a caller asking for a
// URL that is already being fetched waits for that fetch and takes its result
// rather than starting its own. The fetch happens in the middle of serving a
// subscription and may lead straight back to it. A provider redirecting there
// had s-ui call itself, and that call asked the provider again, every round
// spawning the next while its handler sat in the timeout, subscriber long gone.
// The nested request now joins the fetch that caused it; both finish as one.
var externalFetches singleflight.Group

func GetExternalLink(url string) string {
	data, _, _ := externalFetches.Do(url, func() (interface{}, error) {
		return fetchExternalLink(url), nil
	})
	return data.(string)
}

func fetchExternalLink(url string) string {
	response, err := getExternal(url)
	if err != nil {
		logger.Warning("sub: Error making HTTP request:", err)
		return ""
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxExternalBody))
	if err != nil {
		logger.Warning("sub: Error reading response body:", err)
		return ""
	}
	if len(body) == maxExternalBody {
		logger.Warning("sub: external subscription exceeded ", maxExternalBody, " bytes, refusing: ", url)
		return ""
	}

	data := StrOrBase64Encoded(string(body))
	return data
}

// externalNodeTypes lists the outbound types a provider's JSON may hand us:
// plain proxy servers, the same kind of node the share-link parser produces.
// This used to be a deny-list of urltest, direct, selector and block, so every
// other registered type came through -- among them tor, which launches the
// binary in executable_path, and bridge, which configures interfaces and
// firewall rules. Whatever is accepted here is started by the panel's own
// core (subConvert, Add bulk) and handed to every subscriber, so only types
// that merely describe a remote server belong in it.
var externalNodeTypes = []string{
	"socks", "http", "shadowsocks", "snell", "vmess", "trojan", "naive", "ssh",
	"shadowtls", "vless", "anytls", "hysteria", "tuic", "hysteria2",
}

// hostOptions are the fields of those types (dialer, ssh, tls and ech) that
// point at a file, unix socket or network namespace on the machine loading
// the node instead of describing the server. None of them is the provider's
// to choose, and sing-box reads such files without a size limit: a
// certificate_path of /dev/zero is enough to bring the core down.
var hostOptions = []string{
	"protect_path", "netns", "private_key_path",
	"certificate_path", "client_certificate_path", "client_key_path", "config_path",
}

// dropHostOptions deletes every hostOptions key from an external node, at any
// depth of nested objects. Names are compared under case folding because that
// is how sing-box matches option names when it decodes them.
func dropHostOptions(options map[string]interface{}) {
	for key, value := range options {
		if slices.ContainsFunc(hostOptions, func(name string) bool { return strings.EqualFold(key, name) }) {
			delete(options, key)
		} else if nested, ok := value.(map[string]interface{}); ok {
			dropHostOptions(nested)
		}
	}
}

func GetExternalSub(url string) ([]map[string]interface{}, error) {
	return getExternalSub(url, false)
}

func GetExternalSubForClash(url string) ([]map[string]interface{}, error) {
	return getExternalSub(url, true)
}

func getExternalSub(url string, forClash bool) ([]map[string]interface{}, error) {
	var err error
	var result []map[string]interface{}

	if len(url) == 0 {
		return nil, common.NewError("no url")
	}

	data := GetExternalLink(url)
	if len(data) == 0 {
		return nil, common.NewError("no result")
	}

	// if the data is a JSON object
	if strings.HasPrefix(data, "{") && strings.HasSuffix(data, "}") {
		var jsonData map[string]interface{}
		err = json.Unmarshal([]byte(data), &jsonData)
		if err != nil {
			logger.Warning("sub: Error unmarshalling JSON:", err)
			return nil, err
		}
		outbounds, ok := jsonData["outbounds"].([]any)
		if !ok {
			logger.Warning("sub: Error getting outbounds:", err)
			return nil, err
		}
		for _, outbound := range outbounds {
			if len(result) >= maxExternalOutbounds {
				logger.Warning("sub: external subscription reached ", maxExternalOutbounds, " outbounds, ignoring the rest: ", url)
				break
			}
			outboundMap, ok := outbound.(map[string]interface{})
			if ok && len(outboundMap) > 0 {
				oType, _ := outboundMap["type"].(string)
				if slices.Contains(externalNodeTypes, oType) {
					dropHostOptions(outboundMap)
					// same rule as for a link, see withoutPluginCert. sing-box
					// matches a node's field names case-insensitively, so
					// every spelling of plugin_opts has to be covered
					for key, value := range outboundMap {
						if pluginOpts, ok := value.(string); ok && strings.EqualFold(key, "plugin_opts") {
							outboundMap[key] = withoutPluginCert(pluginOpts)
						}
					}
					result = append(result, outboundMap)
				}
			}
		}
		if len(result) == 0 {
			return nil, common.NewError("no result")
		}
		return result, nil
	} else {
		// if data is a text
		parseOutbound := GetOutbound
		if forClash {
			parseOutbound = GetOutboundForClash
		}
		links := strings.Split(data, "\n")
		for _, link := range links {
			if len(result) >= maxExternalOutbounds {
				logger.Warning("sub: external subscription reached ", maxExternalOutbounds, " outbounds, ignoring the rest: ", url)
				break
			}
			link = strings.TrimSpace(link)
			if link == "" {
				continue
			}
			linkToJson, _, err := parseOutbound(link, 0)
			if err == nil && linkToJson != nil && len(*linkToJson) > 0 {
				result = append(result, *linkToJson)
			}
		}
	}
	if len(result) == 0 {
		return nil, common.NewError("no result")
	}
	return result, nil
}
