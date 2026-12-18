package util

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"
)

// maxExternalBody caps what an external subscription may return. The response
// used to be read with io.ReadAll straight into memory, so a URL an operator
// pasted once -- or a host that was later taken over -- could answer with an
// endless stream and take the panel down with it.
const maxExternalBody = 8 << 20 // 8 MiB

// externalClient verifies certificates. InsecureSkipVerify was set here, which
// is exactly the wrong trade for this call: the response is turned into client
// configurations, so anyone able to intercept it chooses the servers every
// client of the panel then connects to.
var externalClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	},
}

func GetExternalLink(url string) string {
	response, err := externalClient.Get(url)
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
			outboundMap, ok := outbound.(map[string]interface{})
			if ok && len(outboundMap) > 0 {
				oType, _ := outboundMap["type"].(string)
				if slices.Contains(externalNodeTypes, oType) {
					dropHostOptions(outboundMap)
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
